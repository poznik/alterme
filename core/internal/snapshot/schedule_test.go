package snapshot

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/poznik/alterme/core/internal/store"
)

func runSnapshot(t *testing.T, m *Manager, kind string) StatusView {
	t.Helper()
	if err := m.StartCreate(t.Context(), kind); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	view, err := m.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func TestRetryAfterDiskFull(t *testing.T) {
	ctx := t.Context()
	st := snapshotTestStore(t)
	now := time.Date(2026, 1, 1, 3, 55, 0, 0, time.UTC)
	sup := &fakeSup{backupsDir: t.TempDir()}
	cfg := Config{Store: st, BackupsDir: sup.backupsDir, Supervisor: sup, Now: func() time.Time { return now }}
	m := NewManager(cfg)
	if err := m.UpdateSettings(ctx, true, 3, 1); err != nil {
		t.Fatal(err)
	}
	base := runSnapshot(t, m, "auto")
	if len(base.Snapshots) != 1 || base.Settings.LastAutoAt == nil || !base.Settings.LastAutoAt.Equal(now) {
		t.Fatalf("first snapshot = %+v", base)
	}
	download := func() []byte {
		t.Helper()
		_, f, size, err := m.OpenDownload(ctx, base.Snapshots[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		data, err := io.ReadAll(f)
		if err != nil || size != base.Snapshots[0].SizeBytes || int64(len(data)) != size {
			t.Fatalf("previous archive: %d bytes, %v", len(data), err)
		}
		return data
	}
	original := download()
	now = now.Add(24 * time.Hour)
	for _, tc := range []struct {
		stage      string
		failCheck  int
		packErr    error
		wantChecks int
	}{
		{"before staging", 1, nil, 1},
		{"before encryption", 2, nil, 2},
		{"writing volume", 0, &os.PathError{Op: "write", Path: "gate.tar.gz", Err: syscall.ENOSPC}, 1},
	} {
		sup.packErr = tc.packErr
		calls := 0
		m.freeBytes = func(string) (uint64, error) {
			calls++
			if calls == tc.failCheck {
				return 0, nil
			}
			return 1 << 30, nil
		}
		failed := runSnapshot(t, m, "auto")
		if calls != tc.wantChecks || !strings.Contains(failed.LastError, "недостаточно места") ||
			len(failed.Snapshots) != 1 || failed.Snapshots[0].ID != base.Snapshots[0].ID ||
			failed.NextRetryAt == nil || !failed.NextRetryAt.Equal(now.Add(10*time.Minute)) ||
			failed.Settings.LastAutoAt == nil || !failed.Settings.LastAutoAt.Equal(*base.Settings.LastAutoAt) {
			t.Fatalf("%s: %d space checks, status = %+v", tc.stage, calls, failed)
		}
		if files, err := filepath.Glob(filepath.Join(cfg.BackupsDir, "work-*")); err != nil || len(files) != 0 {
			t.Fatalf("staging files left behind: %v, %v", files, err)
		}
		if !bytes.Equal(download(), original) {
			t.Fatalf("%s: previous archive changed", tc.stage)
		}
		sup.packErr = nil
		m = NewManager(cfg)
		now = now.Add(9 * time.Minute)
		waiting := runSnapshot(t, m, "auto")
		if waiting.LastError != failed.LastError || waiting.NextRetryAt == nil || !waiting.NextRetryAt.Equal(*failed.NextRetryAt) {
			t.Fatalf("restart lost retry: %+v", waiting)
		}
		now = now.Add(time.Minute)
	}
	retried := runSnapshot(t, m, "auto")
	if retried.LastError != "" || retried.NextRetryAt != nil || retried.Settings.LastAutoAt == nil ||
		!retried.Settings.LastAutoAt.Equal(now) || len(retried.Snapshots) != 1 || retried.Snapshots[0].ID == base.Snapshots[0].ID {
		t.Fatalf("retry outside the scheduled hour = %+v", retried)
	}
}

func TestAutoSnapshotWhileBusy(t *testing.T) {
	ctx := t.Context()
	st := snapshotTestStore(t)
	now := time.Date(2026, 1, 1, 3, 59, 0, 0, time.UTC)
	lock := &sync.Mutex{}
	m := NewManager(Config{Store: st, BackupsDir: t.TempDir(), OpLock: lock, Now: func() time.Time { return now }})
	lock.Lock()
	err := m.StartCreate(ctx, "auto")
	lock.Unlock()
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("busy = %v", err)
	}
	manual := runSnapshot(t, m, "manual")
	if manual.NextRetryAt == nil || manual.Settings.LastAutoAt != nil || manual.LastError != ErrBusy.Error() {
		t.Fatalf("manual snapshot consumed the retry: %+v", manual)
	}
	now = now.Add(10 * time.Minute)
	if got := runSnapshot(t, m, "auto"); len(got.Snapshots) != 2 || got.NextRetryAt != nil {
		t.Fatalf("retry after maintenance = %+v", got)
	}
}

func TestSnapshotRequiresGateWhenNATSIsConfigured(t *testing.T) {
	st := snapshotTestStore(t)
	if err := st.PutNATSUser(t.Context(), store.NATSUser{Name: "gate", Account: "ALTERME", PublicKey: "UA", Seed: []byte("SUA")}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Config{Store: st, BackupsDir: t.TempDir()})
	if got := runSnapshot(t, m, "manual"); len(got.Snapshots) != 0 || !strings.Contains(got.LastError, "gate/volume.tar.gz") {
		t.Fatalf("incomplete snapshot = %+v", got)
	}
}
