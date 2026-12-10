package uiproxy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/server"
	"github.com/poznik/alterme/core/internal/store"
)

func TestUIProxyAuthCookiesAndSigning(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	now := time.Unix(1765346400, 0).UTC()
	authSvc := auth.NewService(st, auth.Config{Now: func() time.Time { return now }})
	code, err := authSvc.IssueSetupCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := authSvc.Setup(ctx, auth.SetupRequest{
		Code: code, Login: "alice", Password: "correct horse battery staple", SnapshotPassword: "another long passphrase",
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotCookie string
	var gotPath, gotAccount, gotRole, gotSig, gotTS, gotCorePort string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		gotPath = r.URL.Path
		gotAccount = r.Header.Get(gate.HeaderAccount)
		gotRole = r.Header.Get(gate.HeaderRole)
		gotSig = r.Header.Get(gate.HeaderSig)
		gotTS = r.Header.Get(gate.HeaderTime)
		gotCorePort = r.Header.Get(gate.HeaderCorePort)
		w.Header().Set("Set-Cookie", "evil=1; Path=/")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	u, _ := url.Parse(upstream.URL)
	key := bytes.Repeat([]byte{0x22}, 32)
	h := New(Config{
		Auth:     authSvc,
		CorePort: 8443,
		Now:      func() time.Time { return now },
		Resolve: func(_ context.Context, name string) (Target, bool, error) {
			if name == "gate" {
				return Target{URL: u, Key: key}, true, nil
			}
			return Target{}, false, nil
		},
	})

	// No session on /api/ returns 401.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ui/gate/api/status", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on API without session, got %d", rec.Code)
	}

	// No session on page navigation redirects to /login on core port.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "https://example.local:8444/ui/gate/", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://example.local:8443/login" {
		t.Fatalf("expected 302 to core login, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Valid session strips Cookie and Set-Cookie, strips /ui/gate prefix, signs request.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/ui/gate/api/status", nil)
	req.AddCookie(&http.Cookie{Name: server.CookieName, Value: tok})
	req.Header.Set(gate.HeaderAccount, "spoofed")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotCookie != "" {
		t.Fatalf("Cookie leaked to upstream: %q", gotCookie)
	}
	if rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("Set-Cookie leaked from upstream: %q", rec.Header().Get("Set-Cookie"))
	}
	if gotPath != "/api/status" || gotAccount != "alice" || gotRole != "owner" || gotCorePort != "8443" {
		t.Fatalf("unexpected forwarded headers/path: path=%q acc=%q role=%q port=%q", gotPath, gotAccount, gotRole, gotCorePort)
	}
	wantSig := gate.SignProxyRequest(key, http.MethodGet, "/api/status", "alice", "owner", gotTS)
	if gotSig != wantSig {
		t.Fatalf("signature mismatch: got %q want %q", gotSig, wantSig)
	}
}
