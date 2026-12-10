//go:build docker

package dockerproxy

// Tests against the real Docker daemon: go test -tags docker. The socket is
// DOCKER_SOCKET or /var/run/docker.sock.

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"

	"github.com/poznik/alterme/core/internal/docker"
)

const realInstall = "alterme-proxytest"

func realProxy(t *testing.T) *docker.Client {
	t.Helper()
	sock := os.Getenv("DOCKER_SOCKET")
	if sock == "" {
		sock = "/var/run/docker.sock"
	}
	if _, err := os.Stat(sock); err != nil {
		t.Skipf("no Docker socket: %v", err)
	}
	listen := filepath.Join(t.TempDir(), "proxy.sock")
	ctx, cancel := context.WithCancel(context.Background())
	p := New(realInstall, sock, slog.New(slog.DiscardHandler))
	done := make(chan struct{})
	go func() { _ = p.Serve(ctx, listen); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	c, err := docker.New("unix://" + listen)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if err := c.Ping(context.Background()); err == nil {
			return c
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("proxy did not answer")
	return nil
}

func forbidden(err error) bool {
	var de *docker.Error
	return errors.As(err, &de) && de.Status == 403
}

// busybox 1.37, pinned by the digest of its index.
const busybox = "busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

func TestRealDaemon(t *testing.T) {
	c := realProxy(t)
	ctx := context.Background()
	labels := map[string]string{LabelInstall: realInstall, LabelRole: "system"}
	vol := realInstall + "-data"
	name := realInstall + "-box"
	t.Cleanup(func() {
		_ = c.ContainerRemove(context.Background(), name, true)
		// Volumes cannot be removed through the proxy: use the socket itself.
		if raw, err := docker.New("unix://" + socketPath()); err == nil {
			_ = raw.ContainerRemove(context.Background(), name, true)
			_ = raw.VolumeRemove(context.Background(), vol)
		}
	})

	if err := c.ImagePull(ctx, "busybox:latest"); !forbidden(err) {
		t.Fatalf("pull by tag: %v", err)
	}
	if err := c.ImagePull(ctx, busybox); err != nil {
		t.Fatalf("pull by digest: %v", err)
	}

	bind := volume.CreateRequest{Name: realInstall + "-bind", Labels: labels,
		DriverOpts: map[string]string{"type": "none", "o": "bind", "device": "/"}}
	if err := c.VolumeCreate(ctx, bind); !forbidden(err) {
		t.Fatalf("bind volume: %v", err)
	}
	if err := c.VolumeCreate(ctx, volume.CreateRequest{Name: vol, Labels: labels}); err != nil {
		t.Fatalf("volume: %v", err)
	}

	base := func() container.CreateRequest {
		return container.CreateRequest{
			Config: &container.Config{Image: busybox, Cmd: []string{"sleep", "60"}, Labels: labels},
			HostConfig: &container.HostConfig{
				NetworkMode: "none",
				Mounts:      []mount.Mount{{Type: mount.TypeVolume, Source: vol, Target: "/data"}},
			},
		}
	}
	privileged := base()
	privileged.HostConfig.Privileged = true
	if _, err := c.ContainerCreate(ctx, name, privileged); !forbidden(err) {
		t.Fatalf("privileged: %v", err)
	}
	hostRoot := base()
	hostRoot.HostConfig.Binds = []string{"/:/host"}
	if _, err := c.ContainerCreate(ctx, name, hostRoot); !forbidden(err) {
		t.Fatalf("host root: %v", err)
	}
	if _, err := c.ContainerCreate(ctx, "busybox-elsewhere", base()); !forbidden(err) {
		t.Fatalf("foreign name: %v", err)
	}

	if _, err := c.ContainerCreate(ctx, name, base()); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := c.ContainerStart(ctx, name); err != nil {
		t.Fatalf("start: %v", err)
	}
	got, err := c.ContainerInspect(ctx, name)
	if err != nil || !got.State.Running || got.HostConfig.Privileged {
		t.Fatalf("inspect: %v %+v", err, got.State)
	}
	list, err := c.ContainerList(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list {
		if s.Labels[LabelInstall] != realInstall {
			t.Fatalf("list shows a container of another installation: %v", s.Names)
		}
	}
	if err := c.ContainerRemove(ctx, name, true); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := c.ContainerInspect(ctx, name); !errors.Is(err, docker.ErrNotFound) {
		t.Fatalf("after remove: %v", err)
	}
}

func socketPath() string {
	if s := os.Getenv("DOCKER_SOCKET"); s != "" {
		return s
	}
	return "/var/run/docker.sock"
}
