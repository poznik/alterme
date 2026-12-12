package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"regexp"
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
	if err := s.ApplyInstanceState(ctx, in, map[string][]byte{"k2": []byte("v2")}, now, false); err != nil {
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
	if ok, err := s.AcknowledgeRestored(ctx, "demo", got.RestoreID); err != nil || !ok {
		t.Fatalf("acknowledge = %v, %v", ok, err)
	}
	got, _ = s.Instance(ctx, "demo")
	if got.PendingRestored || got.RestoreID != "" {
		t.Fatal("expected pending_restored = false")
	}
	if err := s.DeleteInstanceBackup(ctx, "01B1"); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreIDMigrationAndReplay(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "core.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:5] {
		if _, err := db.ExecContext(ctx, m.sql); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `
		PRAGMA user_version = 5;
		INSERT INTO instances (name, module, version, manifest, phase, desired, config, rights_sha256, consented_at, created_at, pending_restored)
		VALUES ('alpha', 'demo', '1.0.0', x'7b7d', 'ready', 'running', x'7b7d', '', 0, 0, 1),
		       ('beta', 'demo', '1.0.0', x'7b7d', 'ready', 'stopped', x'7b7d', '', 0, 0, 0);
		INSERT INTO instance_backups (id, instance, module, version, manifest, config, secrets, rights_sha256, consented_at, has_db, has_volume, created_at)
		VALUES ('old', 'alpha', 'demo', '0.9.0', x'7b7d', x'7b7d', x'7b7d', '', 0, 0, 1, 0)
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	validID := regexp.MustCompile("^[0-9a-f]{32}$")
	old, err := s.InstanceBackup(ctx, "alpha", "old")
	if err != nil || old.Version != "0.9.0" || old.PendingRestored {
		t.Fatalf("migrated backup = %+v, %v", old, err)
	}
	rows, err := s.Instances(ctx)
	if err != nil || len(rows) != 2 || !rows[0].PendingRestored || !validID.MatchString(rows[0].RestoreID) ||
		rows[1].PendingRestored || rows[1].RestoreID != "" {
		t.Fatalf("migrated rows = %+v, %v", rows, err)
	}
	if err := s.MarkAllReadyPendingRestored(ctx); err != nil {
		t.Fatal(err)
	}
	a, err := s.Instance(ctx, "alpha")
	if err != nil || !a.PendingRestored || !validID.MatchString(a.RestoreID) || a.RestoreID == rows[0].RestoreID {
		t.Fatalf("new restore = %+v, %v", a, err)
	}
	b, err := s.Instance(ctx, "beta")
	if err != nil || !b.PendingRestored || !validID.MatchString(b.RestoreID) || b.RestoreID == a.RestoreID {
		t.Fatalf("second instance = %+v, %v", b, err)
	}
	if err := s.ApplyInstanceState(ctx, rows[0], nil, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for _, tc := range []struct {
		id   string
		want bool
	}{{rows[0].RestoreID, false}, {b.RestoreID, false}, {a.RestoreID, true}, {a.RestoreID, false}} {
		if ok, err := reopened.AcknowledgeRestored(ctx, "alpha", tc.id); err != nil || ok != tc.want {
			t.Fatalf("acknowledge %q = %v, %v, want %v", tc.id, ok, err, tc.want)
		}
	}
	if err := reopened.ApplyInstanceState(ctx, a, nil, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Instance(ctx, "alpha")
	if err != nil || got.PendingRestored || got.RestoreID != "" {
		t.Fatalf("stale update revived a completed request: %+v, %v", got, err)
	}
}
