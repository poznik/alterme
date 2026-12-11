package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCatalogIndex(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0).UTC()
	if _, err := s.CatalogIndex(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty: %v", err)
	}
	if err := s.SetCatalogError(ctx, "file:///x", "нет файла", now); err != nil {
		t.Fatal(err)
	}
	if err := s.PutCatalogIndex(ctx, CatalogIndex{Source: "file:///x", Body: []byte(`{}`), SHA256: "ab", FetchedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCatalogError(ctx, "file:///x", "сеть", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	c, err := s.CatalogIndex(ctx)
	if err != nil || string(c.Body) != "{}" || c.Error != "сеть" || !c.FetchedAt.Equal(now) {
		t.Fatalf("index: %+v %v", c, err)
	}
}

func TestInstances(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0).UTC()
	in := Instance{Name: "demo", Module: "demo", Version: "1.0.0", Manifest: []byte(`{}`), Phase: PhaseInstalling,
		Desired: DesiredRunning, Config: []byte(`{}`), RightsSHA256: "ab", ConsentedAt: now, CreatedAt: now}
	if err := s.AddInstance(ctx, in, map[string][]byte{"token": []byte("test-secret")}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddInstance(ctx, in, nil); !errors.Is(err, ErrExists) {
		t.Fatalf("second add: %v", err)
	}
	if err := s.SetInstancePhase(ctx, "demo", PhaseReady); err != nil {
		t.Fatal(err)
	}
	if err := s.SetInstanceDesired(ctx, "nope", DesiredStopped); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := s.PutInstanceSecrets(ctx, "demo", map[string][]byte{"token": []byte("new")}, now); err != nil {
		t.Fatal(err)
	}
	got, err := s.Instance(ctx, "demo")
	if err != nil || got.Phase != PhaseReady || !got.ConsentedAt.Equal(now) {
		t.Fatalf("instance: %+v %v", got, err)
	}
	sec, _ := s.InstanceSecrets(ctx, "demo")
	if string(sec["token"]) != "new" {
		t.Fatalf("secrets: %v", sec)
	}
	if err := s.PutNATSUser(ctx, NATSUser{Name: "mod:demo", Account: "ALTERME", PublicKey: "UD", Seed: []byte("SUD"), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteInstance(ctx, "demo", "mod:demo"); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.Instances(ctx); len(list) != 0 {
		t.Fatalf("left: %v", list)
	}
	if sec, _ := s.InstanceSecrets(ctx, "demo"); len(sec) != 0 {
		t.Fatalf("secrets left: %v", sec)
	}
	if users, _ := s.NATSUsers(ctx); len(users) != 0 {
		t.Fatalf("users left: %v", users)
	}
}

func TestInstanceOpsBackupsAndPendingRestored(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0).UTC()
	in := Instance{
		Name: "demo", Module: "demo", Version: "1.0.0", Manifest: []byte(`{"v":1}`),
		Phase: PhaseReady, Desired: DesiredRunning, Config: []byte(`{"a":1}`),
		RightsSHA256: "h1", ConsentedAt: now, CreatedAt: now,
	}
	if err := s.AddInstance(ctx, in, map[string][]byte{"k": []byte("v1")}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetInstanceOp(ctx, "demo", OpUpdating); err != nil {
		t.Fatal(err)
	}
	got, err := s.Instance(ctx, "demo")
	if err != nil || got.Op != OpUpdating {
		t.Fatalf("op = %q, %v", got.Op, err)
	}
	if n, err := s.ClearAllInstanceOps(ctx); err != nil || n != 1 {
		t.Fatalf("clear ops = %d, %v", n, err)
	}
	if err := s.AddInstanceBackup(ctx, InstanceBackup{
		ID: "01B1", Instance: "demo", Module: "demo", Version: "1.0.0",
		Manifest: []byte(`{"v":1}`), Config: []byte(`{"a":1}`), Secrets: []byte(`{}`),
		RightsSHA256: "h1", ConsentedAt: now, ServiceSpheres: "[]",
		HasDB: true, HasVolume: true, SizeBytes: 42, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	backups, err := s.InstanceBackups(ctx, "demo")
	if err != nil || len(backups) != 1 || backups[0].ID != "01B1" {
		t.Fatalf("backups = %+v, %v", backups, err)
	}
	in.Version = "1.1.0"
	in.Config = []byte(`{"a":2}`)
	in.Op = OpNone
	if err := s.ApplyInstanceState(ctx, in, map[string][]byte{"k2": []byte("v2")}, now); err != nil {
		t.Fatal(err)
	}
	sec, _ := s.InstanceSecrets(ctx, "demo")
	if len(sec) != 1 || string(sec["k2"]) != "v2" {
		t.Fatalf("secrets after ApplyInstanceState = %v", sec)
	}
	if err := s.MarkAllReadyPendingRestored(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Instance(ctx, "demo")
	if !got.PendingRestored {
		t.Fatal("expected pending_restored = true")
	}
	if err := s.SetInstancePendingRestored(ctx, "demo", false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Instance(ctx, "demo")
	if got.PendingRestored {
		t.Fatal("expected pending_restored = false")
	}
	if err := s.DeleteInstanceBackup(ctx, "01B1"); err != nil {
		t.Fatal(err)
	}
}
