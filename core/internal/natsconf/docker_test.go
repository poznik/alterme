//go:build docker

package natsconf_test

// A real NATS server in Docker reads the rendered file, and a changed user
// takes effect by a reload request: go test -tags docker.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/natsconf"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

// connectOnce connects as a user without retries: an error means refused.
func connectOnce(url string, u store.NATSUser) (*nats.Conn, error) {
	kp, err := nkeys.FromSeed(u.Seed)
	if err != nil {
		return nil, err
	}
	return nats.Connect(url, nats.Nkey(u.PublicKey, kp.Sign), nats.Timeout(3*time.Second), nats.NoReconnect())
}

func TestReloadRotatesUser(t *testing.T) {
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

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	users, err := natsconf.EnsureUsers(ctx, st, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := natsconf.Write(dir, natsconf.Render(users, natsconf.DefaultSettings, nil)); err != nil {
		t.Fatal(err)
	}

	image := system.NATSImage.Ref()
	if ok, _ := d.ImageExists(ctx, image); !ok {
		if err := d.ImagePull(ctx, image); err != nil {
			t.Fatal(err)
		}
	}
	name := "alterme-natstest"
	_ = d.ContainerRemove(ctx, name, true)
	t.Cleanup(func() { _ = d.ContainerRemove(context.Background(), name, true) })
	_, err = d.ContainerCreate(ctx, name, container.CreateRequest{
		Config: &container.Config{Image: image, Cmd: []string{"-c", "/etc/nats/" + natsconf.FileName}},
		HostConfig: &container.HostConfig{
			Mounts: []mount.Mount{
				{Type: mount.TypeBind, Source: dir, Target: "/etc/nats", ReadOnly: true},
				{Type: mount.TypeTmpfs, Target: "/data"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ContainerStart(ctx, name); err != nil {
		t.Fatal(err)
	}
	info, err := d.ContainerInspect(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	ep := info.NetworkSettings.Networks["bridge"]
	if ep == nil || !ep.IPAddress.IsValid() {
		t.Fatalf("no address on the default bridge: %+v", info.NetworkSettings.Networks)
	}
	url := "nats://" + ep.IPAddress.String() + ":4222"

	core, _ := natsconf.User(users, natsconf.UserCore)
	sysUser, _ := natsconf.User(users, natsconf.UserSys)
	var sys *nats.Conn
	for i := 0; i < 50; i++ {
		if sys, err = connectOnce(url, sysUser); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("system user: %v", err)
	}
	defer sys.Close()

	hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := natsconf.Healthz(hctx, sys); err != nil {
		t.Fatalf("healthz: %v", err)
	}
	nc, err := connectOnce(url, core)
	if err != nil {
		t.Fatalf("core user: %v", err)
	}
	nc.Close()

	rotated, err := natsconf.Rotate(ctx, st, natsconf.UserCore, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	users, _ = st.NATSUsers(ctx)
	changed, err := natsconf.Write(dir, natsconf.Render(users, natsconf.DefaultSettings, nil))
	if err != nil || !changed {
		t.Fatalf("write: %v %v", changed, err)
	}
	if err := natsconf.Reload(hctx, sys); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if nc, err := connectOnce(url, core); err == nil {
		nc.Close()
		t.Fatal("the old key still works after reload")
	}
	nc, err = connectOnce(url, rotated)
	if err != nil {
		t.Fatalf("the new key: %v", err)
	}
	nc.Close()
}
