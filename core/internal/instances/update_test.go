package instances

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

func versionedManifest(t *testing.T, ver, digestHex, extraYAML string) (*manifest.Manifest, []byte) {
	t.Helper()
	yml := `manifest: 1
id: demo
version: ` + ver + `
name: Блокнот
summary: Проба.
kind: storage
license: Apache-2.0
image: ghcr.io/example/alterme-demo
instances: many
data: {access: none}
storage: {volume: true}
backup: [volume]
config:
  type: object
  properties:
    title: {type: string, default: "Заметки"}
` + extraYAML
	m, err := manifest.ParseYAML([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	m.Image = m.Image + "@sha256:" + digestHex
	m.Raw["image"] = m.Image
	return m, []byte(yml)
}

func TestUpdateAndRollbackFlow(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	backupsDir := t.TempDir()
	runDir := t.TempDir()
	fd := newFakeDocker()
	fd.images[system.PostgresImage.Ref()] = "999:999"

	var unpacked []string
	fd.onStart = func(name string, req container.CreateRequest) {
		if !strings.Contains(name, "-helper-") {
			return
		}
		var sub string
		for _, m := range req.HostConfig.Mounts {
			if m.Target == "/work" && m.VolumeOptions != nil {
				sub = m.VolumeOptions.Subpath
			}
		}
		if strings.Contains(name, "-helper-pack-") && sub != "" {
			_ = os.WriteFile(filepath.Join(backupsDir, sub, "volume.tar.gz"), []byte("fake-tar"), 0o644)
		}
		if strings.Contains(name, "-helper-unpack-") && sub != "" {
			b, _ := os.ReadFile(filepath.Join(backupsDir, sub, "volume.tar.gz"))
			unpacked = append(unpacked, string(b))
		}
	}

	m10, y10 := versionedManifest(t, "1.0.0", strings.Repeat("1", 64), "provides:\n  events: [demo.created.v1]\n")
	m11, y11 := versionedManifest(t, "1.1.0", strings.Repeat("2", 64), "provides:\n  events: [demo.created.v1]\n")
	m20, y20 := versionedManifest(t, "2.0.0", strings.Repeat("3", 64), "provides:\n  events: [demo.created.v1, demo.updated.v1]\n")
	for _, pair := range []struct {
		m *manifest.Manifest
		y []byte
	}{{m10, y10}, {m11, y11}, {m20, y20}} {
		fd.images[pair.m.Image] = "1000:1000"
		fd.files[pair.m.Image] = pair.y
	}

	cat := &fakeCatalog{items: map[string]*manifest.Manifest{
		"demo@1.0.0": m10,
		"demo@1.1.0": m11,
		"demo@2.0.0": m20,
	}}
	sup := system.New(system.Config{Install: "alterme", Docker: fd, Journal: st, Logger: slog.New(slog.DiscardHandler)})
	bus := &fakeBus{}
	opLock := &sync.Mutex{}
	mgr := NewManager(Config{
		Install:      "alterme",
		InstancesDir: runDir,
		BackupsDir:   backupsDir,
		OpLock:       opLock,
		Docker:       fd,
		Store:        st,
		Supervisor:   sup,
		Bus:          bus,
		Catalog:      cat,
		Logger:       slog.New(slog.DiscardHandler),
	})
	mgr.busUsage = emptyBusUsage
	mgr.ensureBus = func(context.Context, string, *manifest.Manifest) error { return nil }
	mgr.cleanupBus = func(context.Context, string, *manifest.Manifest) error { return nil }

	h10 := manifest.RightsHash(manifest.Consent(m10))
	if _, err := mgr.Install(ctx, InstallRequest{
		Module: "demo", Version: "1.0.0", Name: "notes",
		Config: map[string]any{"title": "Моё"}, RightsSHA256: h10,
	}); err != nil {
		t.Fatal(err)
	}
	mgr.Wait()

	opts, err := mgr.AvailableUpdates(ctx, "notes")
	if err != nil || len(opts) != 2 {
		t.Fatalf("updates = %+v, %v", opts, err)
	}
	if opts[0].Version != "2.0.0" || !opts[0].NeedsConsent || opts[1].Version != "1.1.0" || opts[1].NeedsConsent {
		t.Fatalf("unexpected update options: %+v", opts)
	}

	// Busy lock stops concurrent maintenance.
	opLock.Lock()
	if _, err := mgr.Update(ctx, "notes", UpdateRequest{Version: "1.1.0"}); !errors.Is(err, ErrBusy) {
		opLock.Unlock()
		t.Fatalf("expected ErrBusy, got %v", err)
	}
	opLock.Unlock()

	// 1.0 -> 1.1 succeeds without new rights_sha256.
	sum, err := mgr.Update(ctx, "notes", UpdateRequest{Version: "1.1.0"})
	if err != nil || sum.Phase != store.OpUpdating {
		t.Fatalf("update 1.1 = %+v, %v", sum, err)
	}
	mgr.Wait()

	det, err := mgr.Get(ctx, "notes")
	if err != nil || det.Version != "1.1.0" || det.Phase != store.PhaseReady {
		t.Fatalf("after 1.1 update: %+v, %v", det, err)
	}

	// 1.1 -> 2.0 rejects stale consent.
	if _, err := mgr.Update(ctx, "notes", UpdateRequest{Version: "2.0.0", RightsSHA256: h10}); !errors.Is(err, ErrRightsChanged) {
		t.Fatalf("expected ErrRightsChanged, got %v", err)
	}

	// 1.1 -> 2.0 succeeds with new rights_sha256.
	if err := st.MarkAllReadyPendingRestored(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := st.Instance(ctx, "notes")
	if err != nil || before.RestoreID == "" {
		t.Fatalf("before update: %+v, %v", before, err)
	}
	h20 := manifest.RightsHash(manifest.Consent(m20))
	// The installed version fits, but the new event would exceed the limit.
	mgr.busUsage = func(context.Context) (busUsage, error) {
		return busUsage{limit: (256 + 256 + 64) << 20}, nil
	}
	if _, err := mgr.Update(ctx, "notes", UpdateRequest{Version: "2.0.0", RightsSHA256: h20}); !errors.Is(err, ErrJetStreamQuota) {
		t.Fatalf("over-budget update: %v", err)
	}
	mgr.busUsage = emptyBusUsage
	if _, err := mgr.Update(ctx, "notes", UpdateRequest{Version: "2.0.0", RightsSHA256: h20}); err != nil {
		t.Fatalf("update 2.0: %v", err)
	}
	mgr.Wait()

	backups, err := mgr.ListBackups(ctx, "notes")
	if err != nil || len(backups) != 2 || backups[0].Version != "1.1.0" || backups[1].Version != "1.0.0" {
		t.Fatalf("backups = %+v, %v", backups, err)
	}

	// Version 2.0 accepted the job after the 1.1 volume was saved.
	if ok, err := st.AcknowledgeRestored(ctx, "notes", before.RestoreID); err != nil || !ok {
		t.Fatalf("ack after update = %v, %v", ok, err)
	}

	// Roll back to 1.1.0.
	mgr.busUsage = func(context.Context) (busUsage, error) {
		return busUsage{limit: 1}, nil
	}
	if _, err := mgr.Rollback(ctx, "notes", ""); !errors.Is(err, ErrJetStreamQuota) {
		t.Fatalf("over-budget rollback: %v", err)
	}
	mgr.busUsage = emptyBusUsage
	sum, err = mgr.Rollback(ctx, "notes", "")
	if err != nil || sum.Phase != store.OpRollingBack {
		t.Fatalf("rollback = %+v, %v", sum, err)
	}
	mgr.Wait()

	det, err = mgr.Get(ctx, "notes")
	if err != nil || det.Version != "1.1.0" || det.Phase != store.PhaseReady {
		t.Fatalf("after rollback: %+v, %v", det, err)
	}
	if len(unpacked) != 1 || unpacked[0] != "fake-tar" {
		t.Fatalf("unpacked = %v", unpacked)
	}
	after, err := st.Instance(ctx, "notes")
	if err != nil || !after.PendingRestored || after.RestoreID == "" || after.RestoreID == before.RestoreID {
		t.Fatalf("expected a fresh restore request after rollback: %+v, %v", after, err)
	}
	if ok, err := st.AcknowledgeRestored(ctx, "notes", before.RestoreID); err != nil || ok {
		t.Fatalf("late ack = %v, %v", ok, err)
	}
	if ok, err := st.AcknowledgeRestored(ctx, "notes", after.RestoreID); err != nil || !ok {
		t.Fatalf("fresh ack = %v, %v", ok, err)
	}

	// The first backup had no pending request.
	if _, err := mgr.Rollback(ctx, "notes", backups[1].ID); err != nil {
		t.Fatal(err)
	}
	mgr.Wait()
	first, err := st.Instance(ctx, "notes")
	if err != nil || first.Version != "1.0.0" || first.PendingRestored || first.RestoreID != "" {
		t.Fatalf("ordinary rollback: %+v, %v", first, err)
	}
}

func TestPendingRestoredAndClearOpsOnRecover(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	m10, _ := versionedManifest(t, "1.0.0", strings.Repeat("1", 64), "")
	manBytes, _ := json.Marshal(m10.Raw)
	now := time.Now().UTC()
	if err := st.AddInstance(ctx, store.Instance{
		Name: "notes", Module: "demo", Version: "1.0.0", Manifest: manBytes,
		Phase: store.PhaseReady, Desired: store.DesiredRunning, Config: []byte(`{"title":"x"}`),
		RightsSHA256: "h", ConsentedAt: now, Op: store.OpUpdating, PendingRestored: true, CreatedAt: now,
	}, nil); err != nil {
		t.Fatal(err)
	}

	sup := system.New(system.Config{Install: "alterme", Docker: newFakeDocker(), Journal: st, Logger: slog.New(slog.DiscardHandler)})
	mgr := NewManager(Config{Install: "alterme", InstancesDir: t.TempDir(), Store: st, Supervisor: sup})
	mgr.recover(ctx)

	got, err := st.Instance(ctx, "notes")
	if err != nil || got.Op != store.OpNone || !got.PendingRestored {
		t.Fatalf("after recover = %+v, %v", got, err)
	}
}
