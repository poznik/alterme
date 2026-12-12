package snapshot

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/store"
)

func TestAgeKeyBech32Compatibility(t *testing.T) {
	ctx := context.Background()
	h := auth.NewHasher(auth.Params{Memory: 1024, Time: 1, Threads: 1}, 1)
	const pw = "test snapshot passphrase"
	sk, err := auth.NewSnapshotKey(ctx, h, pw)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := auth.SnapshotPrivateKey(ctx, h, sk.KDF, pw)
	if err != nil {
		t.Fatal(err)
	}

	rec, recStr, err := RecipientFromPublicKey(sk.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	id, err := IdentityFromPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if id.Recipient().String() != rec.String() || rec.String() != recStr {
		t.Fatalf("recipient mismatch: id->rec=%q rec=%q", id.Recipient().String(), recStr)
	}

	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, rec)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("secret payload"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := Decrypt(priv, &buf)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "secret payload" {
		t.Fatalf("decrypted = %q, %v", got, err)
	}
}

type fakeSup struct {
	backupsDir string
	packErr    error
}

func (f *fakeSup) Suspend(context.Context, string) error { return nil }
func (f *fakeSup) Resume(context.Context, string) error  { return nil }
func (f *fakeSup) PackVolume(_ context.Context, _, workSubpath, outFilename string) error {
	if err := os.WriteFile(filepath.Join(f.backupsDir, workSubpath, outFilename), []byte("tar-data"), 0o644); err != nil {
		return err
	}
	return f.packErr
}
func (f *fakeSup) DumpDatabase(_ context.Context, _, _, workSubpath, outFilename string) error {
	return os.WriteFile(filepath.Join(f.backupsDir, workSubpath, outFilename), []byte("pg-dump"), 0o644)
}
func (f *fakeSup) ContainerName(c string) string                        { return "alterme-" + c }
func (f *fakeSup) Record(context.Context, string, string, string, *int) {}

const snapPw = "another long passphrase here"

func snapshotTestStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	svc := auth.NewService(st, auth.Config{PasswordParams: auth.Params{Memory: 1024, Time: 1, Threads: 1}, SnapshotParams: auth.Params{Memory: 1024, Time: 1, Threads: 1}})
	code, _ := svc.IssueSetupCode(ctx)
	if _, _, err := svc.Setup(ctx, auth.SetupRequest{
		Code: code, Login: "alice", Password: "correct horse battery staple", SnapshotPassword: snapPw,
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestFailedAutoSnapshotIsNotASuccess(t *testing.T) {
	ctx := t.Context()
	st := snapshotTestStore(t)
	now := time.Date(2026, 1, 1, 3, 55, 0, 0, time.UTC)
	m := NewManager(Config{Store: st, Now: func() time.Time { return now }})
	if err := m.StartCreate(ctx, "auto"); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	view, err := m.Status(ctx)
	if err != nil || view.LastError == "" || view.Settings.LastAutoAt != nil {
		t.Fatalf("failed snapshot = %+v, %v", view, err)
	}
}

func TestSnapshotCreateRotateAndDownload(t *testing.T) {
	ctx := context.Background()
	st := snapshotTestStore(t)
	h := auth.NewHasher(auth.Params{Memory: 1024, Time: 1, Threads: 1}, 1)
	now := time.Unix(1_765_000_000, 0).UTC()
	if err := st.AddInstance(ctx, store.Instance{
		Name: "notes-secret-name", Module: "demo", Version: "1.0.0",
		Manifest: []byte(`{"manifest":1,"id":"demo","version":"1.0.0","name":"D","summary":"S","kind":"storage","license":"Apache-2.0","image":"example.com/d@sha256:` + strings.Repeat("a", 64) + `","instances":"many","data":{"access":"none"},"storage":{"volume":true,"database":true},"backup":["volume","database"]}`),
		Phase:    store.PhaseReady, Desired: store.DesiredRunning, Config: []byte(`{}`),
		RightsSHA256: "h", ConsentedAt: now, CreatedAt: now,
	}, nil); err != nil {
		t.Fatal(err)
	}

	backupsDir := t.TempDir()
	var tick int
	opLock := &sync.Mutex{}
	mgr := NewManager(Config{
		Install:    "alterme",
		Version:    "1.0.0",
		BackupsDir: backupsDir,
		PGHost:     "alterme-postgres",
		OpLock:     opLock,
		Store:      st,
		Supervisor: &fakeSup{backupsDir: backupsDir},
		Logger:     slog.New(slog.DiscardHandler),
		Now: func() time.Time {
			tick++
			return now.Add(time.Duration(tick) * time.Minute)
		},
	})

	if err := mgr.UpdateSettings(ctx, true, 3, 2); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := mgr.StartCreate(ctx, "manual"); err != nil {
			t.Fatal(err)
		}
		mgr.Wait()
	}

	view, err := mgr.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Snapshots) != 2 {
		t.Fatalf("expected 2 retained snapshots, got %d", len(view.Snapshots))
	}

	fn, f, sz, err := mgr.OpenDownload(ctx, view.Snapshots[0].ID)
	if err != nil || sz == 0 || !strings.HasSuffix(fn, ".tar") {
		t.Fatalf("OpenDownload = %q %d %v", fn, sz, err)
	}
	_ = f.Close()

	archivePath := filepath.Join(backupsDir, "snapshots", view.Snapshots[0].Filename)
	meta, err := ReadMeta(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	// Outer tar and meta.json must not reveal instance names.
	rawOuter, _ := os.ReadFile(archivePath)
	if bytes.Contains(rawOuter, []byte("notes-secret-name")) {
		t.Fatal("outer snapshot archive leaked instance name")
	}
	pubKey, _ := base64.RawURLEncoding.DecodeString(meta.PublicKey)
	if ok, _ := auth.CheckSnapshotPassword(ctx, h, auth.SnapshotKey{PublicKey: pubKey, KDF: meta.KDF}, "wrong password"); ok {
		t.Fatal("wrong password accepted by meta.json")
	}
	priv, err := auth.SnapshotPrivateKey(ctx, h, meta.KDF, snapPw)
	if err != nil {
		t.Fatal(err)
	}
	tr, closeFn, err := OpenEncryptedPayload(archivePath, priv)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeFn() }()
	var entries []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, hdr.Name)
	}
	wantEntries := map[string]bool{
		"snapshot.json":                       true,
		"core/core.db":                        true,
		"gate/volume.tar.gz":                  true,
		"postgres/mod_notes_secret_name.dump": true,
		"volumes/notes-secret-name.tar.gz":    true,
	}
	for _, e := range entries {
		delete(wantEntries, e)
	}
	if len(wantEntries) != 0 {
		t.Fatalf("missing payload entries: %v (got %v)", wantEntries, entries)
	}
	_ = tar.TypeReg
}
