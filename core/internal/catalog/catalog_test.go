package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/poznik/alterme/core/internal/store"
)

const sampleIndex = `{
  "catalog": 1,
  "modules": [
    {
      "manifest": 1,
      "id": "demo",
      "version": "1.0.0",
      "name": "Demo",
      "summary": "Old summary",
      "kind": "other",
      "license": "Apache-2.0",
      "image": "ghcr.io/poznik/alterme-demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "instances": "many",
      "provides": {},
      "uses": {},
      "data": {"access": "none"}
    },
    {
      "manifest": 1,
      "id": "demo",
      "version": "1.10.0",
      "name": "Demo",
      "summary": "Latest summary",
      "kind": "other",
      "license": "Apache-2.0",
      "image": "ghcr.io/poznik/alterme-demo@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
      "instances": "many",
      "provides": {},
      "uses": {},
      "data": {"access": "none"}
    }
  ]
}`

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestFileRefreshAndPersistence(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "index.json")
	if err := os.WriteFile(p, []byte(sampleIndex), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1_800_000_000, 0).UTC()
	src := "file://" + filepath.ToSlash(p)
	svc, err := New(ctx, Config{Source: src, Store: st, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	snap := svc.Snapshot()
	if snap.Error != "" || snap.FetchedAt == nil || !snap.FetchedAt.Equal(now) {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if len(snap.Modules) != 1 || snap.Modules[0].Summary != "Latest summary" {
		t.Fatalf("modules: %+v", snap.Modules)
	}
	if got := snap.Modules[0].Versions; len(got) != 2 || got[0] != "1.10.0" || got[1] != "1.0.0" {
		t.Fatalf("versions order: %v", got)
	}
	if m, ok := svc.Find("demo", "1.0.0"); !ok || m.ID != "demo" {
		t.Fatalf("find failed: %v %v", m, ok)
	}

	// Corrupt file: error recorded, previous good index stays intact.
	if err := os.WriteFile(p, []byte(`{"catalog": 99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.Refresh(ctx); err == nil {
		t.Fatal("expected refresh error")
	}
	snap = svc.Snapshot()
	if snap.Error == "" || len(snap.Modules) != 1 {
		t.Fatalf("expected error with preserved modules: %+v", snap)
	}

	// New service reloads the cached index and last error from SQLite.
	svc2, err := New(ctx, Config{Source: src, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	snap2 := svc2.Snapshot()
	if snap2.Error == "" || len(snap2.Modules) != 1 {
		t.Fatalf("reloaded snapshot: %+v", snap2)
	}
}

func TestHTTPSRefreshAndInvalidSource(t *testing.T) {
	ctx := context.Background()
	if _, err := New(ctx, Config{Source: "http://example.com/index.json"}); err == nil {
		t.Fatal("expected http scheme to be rejected")
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(sampleIndex))
	}))
	defer srv.Close()

	st := openTestStore(t)
	svc, err := New(ctx, Config{Source: srv.URL + "/index.json", Store: st, Client: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.Find("demo", "1.10.0"); !ok {
		t.Fatal("expected demo 1.10.0")
	}
}
