package store

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "core.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func TestMigrateEmptyAndReopen(t *testing.T) {
	ctx := context.Background()
	s, path := openTemp(t)
	want, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := s.version(ctx); v != len(want) {
		t.Fatalf("version = %d, want %d", v, len(want))
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = again.Close() }()
	if v, _ := again.version(ctx); v != len(want) {
		t.Fatalf("version after reopen = %d", v)
	}
}

func TestMigrateExistingUIInstanceProxyKey(t *testing.T) {
	ctx := context.Background()
	s, path := openTemp(t)
	if _, err := s.db.ExecContext(ctx, `
		ALTER TABLE instances DROP COLUMN proxy_key;
		ALTER TABLE instances DROP COLUMN op;
		ALTER TABLE instances DROP COLUMN pending_restored;
		DROP TABLE instance_backups;
		DROP TABLE snapshot_settings;
		DROP TABLE snapshots;
		PRAGMA user_version = 3;
		INSERT INTO instances (name, module, version, manifest, phase, desired, config, rights_sha256, consented_at, created_at)
		VALUES ('demo', 'demo', '1.0.0', x'7b7d', 'ready', 'running', x'7b7d', '', 0, 0)
	`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = again.Close() }()

	in, err := again.Instance(ctx, "demo")
	if err != nil || len(in.ProxyKey) != 0 {
		t.Fatalf("existing instance after migration: %v", err)
	}
	if _, err := again.EnsureInstanceProxyKey(ctx, in.Name, []byte{1, 2, 3}); err == nil {
		t.Fatal("stored a malformed proxy key")
	}
	want := make([]byte, 32)
	got, err := again.EnsureInstanceProxyKey(ctx, in.Name, want)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("initialize key for existing instance: %v", err)
	}
	in, err = again.Instance(ctx, "demo")
	if err != nil || !bytes.Equal(in.ProxyKey, want) {
		t.Fatalf("load initialized proxy key: %v", err)
	}
}

func TestRefusesNewerDatabase(t *testing.T) {
	ctx := context.Background()
	s, path := openTemp(t)
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path); !errors.Is(err, ErrTooNew) {
		t.Fatalf("err = %v, want ErrTooNew", err)
	}
}

func TestOneOwnerBySchema(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t)
	insert := func(login string) error {
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO accounts (login, role, password_hash, created_at, password_at) VALUES (?, 'owner', 'x', 0, 0)`, login)
		return err
	}
	if err := insert("alice"); err != nil {
		t.Fatal(err)
	}
	if err := insert("bob"); err == nil {
		t.Fatal("second owner inserted")
	}
}

func TestRegisterOwner(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t)
	now := time.Unix(1_765_000_000, 0).UTC()
	code := []byte("code-hash")

	if err := s.ReplaceSetupCode(ctx, code, now); err != nil {
		t.Fatal(err)
	}
	acc := Account{Login: "alice", PasswordHash: "h", CreatedAt: now, PasswordAt: now}
	key := SnapshotKey{PublicKey: []byte("pub"), KDF: "kdf", CreatedAt: now}
	sess := Session{TokenHash: []byte("t1"), CreatedAt: now, SeenAt: now}

	if _, err := s.RegisterOwner(ctx, []byte("wrong"), acc, key, sess); !errors.Is(err, ErrBadCode) {
		t.Fatalf("wrong code: err = %v", err)
	}
	got, err := s.RegisterOwner(ctx, code, acc, key, sess)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if got.Role != RoleOwner || got.ID == 0 {
		t.Fatalf("account = %+v", got)
	}
	if _, err := s.RegisterOwner(ctx, code, Account{Login: "bob"}, key, Session{TokenHash: []byte("t2")}); !errors.Is(err, ErrOwnerExists) {
		t.Fatalf("second register: err = %v", err)
	}
	if ok, _ := s.CheckSetupCode(ctx, code); ok {
		t.Fatal("setup code survived registration")
	}
	if err := s.ReplaceSetupCode(ctx, code, now); !errors.Is(err, ErrOwnerExists) {
		t.Fatalf("new code after owner: err = %v", err)
	}

	sessGot, accGot, err := s.SessionAccount(ctx, []byte("t1"))
	if err != nil || accGot.Login != "alice" || !sessGot.CreatedAt.Equal(now) {
		t.Fatalf("session = %+v, %+v, %v", sessGot, accGot, err)
	}
	k, err := s.SnapshotKey(ctx)
	if err != nil || string(k.PublicKey) != "pub" {
		t.Fatalf("snapshot key = %+v, %v", k, err)
	}
}

func TestSessions(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t)
	now := time.Unix(1_765_000_000, 0).UTC()
	if err := s.ReplaceSetupCode(ctx, []byte("c"), now); err != nil {
		t.Fatal(err)
	}
	acc, err := s.RegisterOwner(ctx, []byte("c"),
		Account{Login: "alice", PasswordHash: "h", CreatedAt: now, PasswordAt: now},
		SnapshotKey{PublicKey: []byte("p"), KDF: "k", CreatedAt: now},
		Session{TokenHash: []byte("a"), CreatedAt: now, SeenAt: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{"b", "c"} {
		if err := s.CreateSession(ctx, Session{TokenHash: []byte(tok), AccountID: acc.ID, CreatedAt: now, SeenAt: now}); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.UpdatePassword(ctx, acc.ID, "h2", now, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SessionAccount(ctx, []byte("b")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other session after password change: %v", err)
	}
	_, a, err := s.SessionAccount(ctx, []byte("a"))
	if err != nil || a.PasswordHash != "h2" {
		t.Fatalf("kept session: %+v, %v", a, err)
	}

	later := now.Add(time.Hour)
	if err := s.TouchSession(ctx, []byte("a"), later); err != nil {
		t.Fatal(err)
	}
	n, err := s.DeleteExpiredSessions(ctx, now.Add(time.Minute), now.Add(-time.Hour))
	if err != nil || n != 0 {
		t.Fatalf("expired = %d, %v", n, err)
	}
	n, err = s.DeleteExpiredSessions(ctx, later.Add(time.Minute), now.Add(-time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("expired = %d, %v", n, err)
	}
}

func TestBackupToClearSessionsAndSnapshots(t *testing.T) {
	ctx := context.Background()
	s, _ := openTemp(t)
	now := time.Unix(1_765_000_000, 0).UTC()
	if err := s.ReplaceSetupCode(ctx, []byte("c"), now); err != nil {
		t.Fatal(err)
	}
	acc, err := s.RegisterOwner(ctx, []byte("c"),
		Account{Login: "alice", PasswordHash: "h", CreatedAt: now, PasswordAt: now},
		SnapshotKey{PublicKey: []byte("pub1"), KDF: "kdf1", CreatedAt: now},
		Session{TokenHash: []byte("tok1"), CreatedAt: now, SeenAt: now})
	if err != nil {
		t.Fatal(err)
	}
	_ = acc

	if err := s.UpdateSnapshotKey(ctx, SnapshotKey{PublicKey: []byte("pub2"), KDF: "kdf2", CreatedAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	sk, err := s.SnapshotKey(ctx)
	if err != nil || string(sk.PublicKey) != "pub2" || sk.KDF != "kdf2" {
		t.Fatalf("updated snapshot key = %+v, %v", sk, err)
	}

	dest := filepath.Join(t.TempDir(), "copy.db")
	if err := s.BackupTo(ctx, dest); err != nil {
		t.Fatal(err)
	}
	copied, err := Open(ctx, dest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = copied.Close() }()
	if ok, err := copied.HasOwner(ctx); err != nil || !ok {
		t.Fatalf("copied db HasOwner = %v, %v", ok, err)
	}
	if err := copied.ClearSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := copied.SessionAccount(ctx, []byte("tok1")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session after ClearSessions = %v", err)
	}

	set, err := s.SnapshotSettings(ctx)
	if err != nil || !set.Enabled || set.HourUTC != 3 || set.Keep != 7 {
		t.Fatalf("default settings = %+v, %v", set, err)
	}
	if err := s.UpdateSnapshotSettings(ctx, false, 15, 3); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLastAutoSnapshot(ctx, now); err != nil {
		t.Fatal(err)
	}
	set, err = s.SnapshotSettings(ctx)
	if err != nil || set.Enabled || set.HourUTC != 15 || set.Keep != 3 || !set.LastAutoAt.Equal(now) {
		t.Fatalf("updated settings = %+v, %v", set, err)
	}

	sn := Snapshot{ID: "01S", Filename: "snap.tar", Kind: "manual", SizeBytes: 123, KeyFingerprint: "fp", CreatedAt: now}
	if err := s.AddSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	gotSn, err := s.Snapshot(ctx, "01S")
	if err != nil || gotSn.Filename != "snap.tar" {
		t.Fatalf("snapshot = %+v, %v", gotSn, err)
	}
	list, err := s.Snapshots(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("snapshots = %+v, %v", list, err)
	}
	if err := s.DeleteSnapshot(ctx, "01S"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Snapshot(ctx, "01S"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted snapshot = %v", err)
	}
}
