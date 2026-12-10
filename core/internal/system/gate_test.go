package system

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/poznik/alterme/core/internal/natsconf"
	"github.com/poznik/alterme/core/internal/store"
)

type coreListingDocker struct {
	*fakeDocker
	coreImageID string
}

func (d *coreListingDocker) ContainerList(context.Context, map[string]string) ([]container.Summary, error) {
	return []container.Summary{{
		ID:      "core-id",
		ImageID: d.coreImageID,
		State:   container.StateRunning,
	}}, nil
}

func TestSupervisorReconcileRunningGateNoDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	coreDigest := "sha256:" + strings.Repeat("ab", 32)
	d := &coreListingDocker{fakeDocker: newFakeDocker(), coreImageID: coreDigest}
	d.images[coreDigest] = true

	sup := New(Config{Install: "testinst", Docker: d, Journal: st})
	bus := NewNATS(sup, nil, st, t.TempDir())
	g := NewGate(sup, bus, st, filepath.Join(t.TempDir(), "gate"), "1.0.0")
	sup.Add(g)

	// First pass creates and starts <install>-gate; second pass exercises StateRunning under Supervisor.
	sup.Reconcile(ctx)
	sup.Reconcile(ctx)

	var found *Status
	for _, s := range sup.Statuses() {
		if s.Name == "gate" {
			cp := s
			found = &cp
		}
	}
	if found == nil {
		t.Fatal("gate status missing")
	}
	if found.State != StateStarting && found.State != StateRunning {
		t.Fatalf("unexpected gate state: %+v", *found)
	}
	if found.Image == "" {
		t.Fatalf("gate image empty: %+v", *found)
	}
}

func TestGatePrepareAndSpec(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	sup := New(Config{Install: "testinst", Docker: newFakeDocker(), Journal: st})
	bus := NewNATS(sup, nil, st, t.TempDir())
	confDir := filepath.Join(t.TempDir(), "gate")
	g := NewGate(sup, bus, st, confDir, "1.0.0")

	if err := g.Prepare(ctx, false); err != nil {
		t.Fatal(err)
	}

	rawCfg, err := os.ReadFile(filepath.Join(confDir, "gate.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		NATSURL  string `json:"nats_url"`
		Listen   string `json:"listen"`
		CoreNKey string `json:"core_nkey"`
	}
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.NATSURL != "nats://testinst-nats:4222" || cfg.Listen != ":8080" {
		t.Fatalf("unexpected gate.json: %+v", cfg)
	}
	users, err := st.NATSUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	core, ok := natsconf.User(users, natsconf.UserCore)
	if !ok || cfg.CoreNKey != core.PublicKey || bytes.Contains(rawCfg, core.Seed) {
		t.Fatal("gate config does not contain only the public core NKey")
	}

	key1, err := g.ProxyKey(ctx)
	if err != nil || len(key1) != 32 {
		t.Fatalf("proxy key: len=%d err=%v", len(key1), err)
	}
	key2, err := g.ProxyKey(ctx)
	if err != nil || string(key1) != string(key2) {
		t.Fatalf("proxy key not stable")
	}

	spec := g.Spec()
	if spec.HostConfig.NetworkMode != "testinst" || !spec.HostConfig.ReadonlyRootfs {
		t.Fatalf("unexpected gate sandbox: %+v", spec.HostConfig)
	}
	var foundSubpath bool
	for _, m := range spec.HostConfig.Mounts {
		if m.Type == mount.TypeVolume && m.Target == "/run/alterme" && m.ReadOnly &&
			m.VolumeOptions != nil && m.VolumeOptions.Subpath == "gate" {
			foundSubpath = true
		}
	}
	if !foundSubpath {
		t.Fatalf("missing read-only Subpath gate mount: %+v", spec.HostConfig.Mounts)
	}

	g.recordCanary(ctx, "leak", "probe-b отдал work")
	g.recordCanary(ctx, "ok", "проверено")
	evts, err := st.ComponentEvents(ctx, 10, 0)
	if err != nil || len(evts) != 2 {
		t.Fatalf("events: %+v err=%v", evts, err)
	}
	if evts[0].Kind != KindCanaryOK || evts[1].Kind != KindCanaryLeak {
		t.Fatalf("unexpected event kinds: %+v", evts)
	}
}
