//go:build docker

package dlq_test

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/nats-io/nats.go"

	"github.com/poznik/alterme/core/internal/dlq"
	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/system"
)

type staticBus struct{ nc *nats.Conn }

func (b staticBus) Core() (*nats.Conn, error) { return b.nc, nil }

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestMaxDeliveriesAdvisoryRetryAndDiscard(t *testing.T) {
	sock := os.Getenv("DOCKER_SOCKET")
	if sock == "" {
		sock = "/var/run/docker.sock"
	}
	if _, err := os.Stat(sock); err != nil {
		t.Skipf("no Docker socket: %v", err)
	}
	d, err := docker.New("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	image := system.NATSImage.Ref()
	if ok, _ := d.ImageExists(ctx, image); !ok {
		if err := d.ImagePull(ctx, image); err != nil {
			t.Fatal(err)
		}
	}

	port := freePort(t)
	cname := "alterme-dlqtest-nats"
	_ = d.ContainerRemove(ctx, cname, true)
	t.Cleanup(func() { _ = d.ContainerRemove(context.Background(), cname, true) })

	_, err = d.ContainerCreate(ctx, cname, container.CreateRequest{
		Config: &container.Config{
			Image: image,
			Cmd:   []string{"-js", "-sd", "/data"},
		},
		HostConfig: &container.HostConfig{
			PortBindings: network.PortMap{
				network.MustParsePort("4222/tcp"): {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: fmt.Sprintf("%d", port)}},
			},
			Mounts: []mount.Mount{{Type: mount.TypeTmpfs, Target: "/data"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ContainerStart(ctx, cname); err != nil {
		t.Fatal(err)
	}

	var nc *nats.Conn
	url := fmt.Sprintf("nats://127.0.0.1:%d", port)
	for range 50 {
		nc, err = nats.Connect(url, nats.Timeout(time.Second))
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("connect nats: %v", err)
	}
	defer nc.Close()

	mgr := dlq.NewManager(dlq.Config{Bus: staticBus{nc: nc}, Logger: slog.New(slog.DiscardHandler)})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go mgr.Run(runCtx)
	time.Sleep(200 * time.Millisecond)

	js, err := nc.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.AddStream(&nats.StreamConfig{
		Name: "PROBE_PINGED_V1", Subjects: []string{"evt.probe.pinged.v1.*"}, Storage: nats.MemoryStorage,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.AddConsumer("PROBE_PINGED_V1", &nats.ConsumerConfig{
		Durable:       "worker--probe-pinged-v1",
		AckPolicy:     nats.AckExplicitPolicy,
		FilterSubject: "evt.probe.pinged.v1.*",
		AckWait:       300 * time.Millisecond,
		MaxDeliver:    2,
		DeliverPolicy: nats.DeliverAllPolicy,
	}); err != nil {
		t.Fatal(err)
	}

	msg := nats.NewMsg("evt.probe.pinged.v1.sender")
	msg.Data = []byte(`{"secret":"must-not-show"}`)
	msg.Header.Set("ce-id", "01DLQTEST00000000000000001")
	msg.Header.Set("ce-source", "alterme://sender")
	msg.Header.Set("ce-type", "probe.pinged.v1")
	msg.Header.Set("ce-time", "2026-12-11T00:00:00Z")
	msg.Header.Set("Nats-Msg-Id", "01DLQTEST00000000000000001")
	if _, err := js.PublishMsg(msg); err != nil {
		t.Fatal(err)
	}

	// Pull twice and let ack_wait expire twice so MAX_DELIVERIES fires.
	sub, err := js.PullSubscribe("evt.probe.pinged.v1.*", "worker--probe-pinged-v1", nats.Bind("PROBE_PINGED_V1", "worker--probe-pinged-v1"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		msgs, err := sub.Fetch(1, nats.MaxWait(3*time.Second))
		if err != nil || len(msgs) != 1 {
			t.Fatalf("fetch %d = %v, %d", i, err, len(msgs))
		}
		if err := msgs[0].Nak(); err != nil {
			t.Fatalf("nak %d: %v", i, err)
		}
	}
	_, _ = sub.Fetch(1, nats.MaxWait(500*time.Millisecond))

	var items []dlq.Item
	for range 40 {
		items, err = mgr.List(ctx, dlq.Filter{})
		if err == nil && len(items) == 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 dead letter, got %d (err=%v)", len(items), err)
	}
	if items[0].Reason != "max_deliveries" || items[0].Instance != "worker" || items[0].ID != "01DLQTEST00000000000000001" {
		t.Fatalf("unexpected dlq item: %+v", items[0])
	}

	// Retry must republish to evt.probe.pinged.v1.sender and remove from DEAD_LETTER.
	if err := mgr.Retry(ctx, items[0].Seq); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if after, err := mgr.List(ctx, dlq.Filter{}); err != nil || len(after) != 0 {
		t.Fatalf("dlq after retry = %+v, %v", after, err)
	}
	// Because the consumer dropped its previous message when MAX_DELIVERIES fired? Wait:
	// JetStream keeps consumer cursor and delivers the newly published message!
	msgs, err := sub.Fetch(1, nats.MaxWait(2*time.Second))
	if err != nil || len(msgs) != 1 || msgs[0].Header.Get("ce-id") != "01DLQTEST00000000000000001" {
		t.Fatalf("replayed msg = %v, %d", err, len(msgs))
	}
	_ = msgs[0].AckSync()

	// Publish a second message directly to DEAD_LETTER and Discard it.
	if _, err := js.Publish("evt.sys.dead-letter.v1.worker", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	items, err = mgr.List(ctx, dlq.Filter{})
	if err != nil || len(items) != 1 {
		t.Fatalf("dlq before discard = %+v, %v", items, err)
	}
	if err := mgr.Discard(ctx, items[0].Seq); err != nil {
		t.Fatalf("discard: %v", err)
	}
	if after, err := mgr.List(ctx, dlq.Filter{}); err != nil || len(after) != 0 {
		t.Fatalf("dlq after discard = %+v, %v", after, err)
	}
}
