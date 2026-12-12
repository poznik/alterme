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
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/server"
	"github.com/poznik/alterme/core/internal/store"
)

func moduleOwner(t *testing.T) (*auth.Service, string, time.Time) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Unix(1_765_346_400, 0)
	cheap := auth.Params{Memory: 1024, Time: 1, Threads: 1}
	svc := auth.NewService(st, auth.Config{
		Now: func() time.Time { return now }, PasswordParams: cheap, SnapshotParams: cheap,
	})
	code, err := svc.IssueSetupCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := svc.Setup(ctx, auth.SetupRequest{
		Code: code, Login: "alice", Password: "correct horse battery staple", SnapshotPassword: "another long passphrase",
	})
	if err != nil {
		t.Fatal(err)
	}

	return svc, token, now
}

func TestModuleProxyServesOnlySandboxedHTML(t *testing.T) {
	svc, token, now := moduleOwner(t)
	type forwarded struct {
		path, query, method, host string
		header                    http.Header
	}
	seen := make(chan forwarded, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- forwarded{r.URL.Path, r.URL.RawQuery, r.Method, r.Host, r.Header.Clone()}
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/go", http.StatusFound)
		case "/javascript":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write([]byte("alert(1)"))
		default:
			w.Header().Set("Link", "</ui/gate/api/status>; rel=preload; as=script")
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Set-Cookie", "theme=example; Path=/")
			w.Header().Set("Clear-Site-Data", `"cookies", "storage"`)
			w.Header().Set("Refresh", "0; url=/ui/gate/")
			w.Header().Set("Location", "/ui/gate/")
			w.Header().Set("Content-Security-Policy", "script-src 'unsafe-inline'")
			w.Header().Set("Service-Worker-Allowed", "/")
			w.Header().Set("X-Content-Type-Options", "off")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("WWW-Authenticate", `Basic realm="example"`)
			w.Header().Set("Trailer", "Content-Security-Policy")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<h1>Page</h1>"))
		}
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{0x2a}, 32)
	h := New(Config{
		Auth: svc, CorePort: 8443, Now: func() time.Time { return now },
		Resolve: func(_ context.Context, name string) (Target, bool, error) {
			return Target{
				URL: u, Key: key,
				Pages: []manifest.UIPage{{Path: "/"}, {Path: "/status/"}, {Path: "/javascript"}, {Path: "/redirect"}},
			}, name == "demo", nil
		},
	})
	request := func(method, path, dest string, authenticated bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://example.com:8444"+path, nil)
		if authenticated {
			req.AddCookie(&http.Cookie{Name: server.CookieName, Value: token})
		}
		req.Header.Set("Authorization", "Bearer example")
		req.Header.Set("X-Forwarded-Host", "example.net")
		req.Header.Set("X-AlterMe-Account", "spoofed")
		req.Header.Set("X-AlterMe-Core-Port", "1234")
		req.Header.Set("Sec-Fetch-Dest", dest)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	unauthenticated := request(http.MethodGet, "/ui/demo/", "document", false)
	if unauthenticated.Code != http.StatusFound || unauthenticated.Header().Get("Location") != "https://example.com:8443/login" {
		t.Fatalf("module page without a session: %d %v", unauthenticated.Code, unauthenticated.Header())
	}

	slash := request(http.MethodGet, "/ui/demo?mode=1", "document", true)
	if slash.Code != http.StatusTemporaryRedirect || slash.Header().Get("Location") != "/ui/demo/?mode=1" {
		t.Fatalf("module path without trailing slash: %d %v", slash.Code, slash.Header())
	}

	allowed := request(http.MethodGet, "/ui/demo/status/?mode=1", "document", true)
	if allowed.Code != http.StatusOK || allowed.Body.String() != "<h1>Page</h1>" {
		t.Fatalf("module page: %d %q", allowed.Code, allowed.Body.String())
	}
	header := allowed.Header()
	if header.Get("Content-Type") != "text/html; charset=utf-8" || header.Get("X-Content-Type-Options") != "nosniff" ||
		header.Get("Content-Security-Policy") != moduleCSP || header.Get("Cache-Control") != "no-store" {
		t.Fatalf("module security headers: %v", header)
	}
	for _, k := range []string{"Link", "Set-Cookie", "Clear-Site-Data", "Refresh", "Location", "Service-Worker-Allowed",
		"Access-Control-Allow-Origin", "WWW-Authenticate", "Trailer"} {
		if header.Get(k) != "" {
			t.Errorf("upstream %s leaked: %q", k, header.Get(k))
		}
	}
	select {
	case got := <-seen:
		if got.path != "/status/" || got.query != "mode=1" || got.method != http.MethodGet || got.host != u.Host {
			t.Errorf("unexpected upstream path, method or host: %+v", got)
		}
		for _, k := range []string{"Cookie", "X-Forwarded-Host", "Authorization", "X-AlterMe-Core-Port", "Sec-Fetch-Dest"} {
			if got.header.Get(k) != "" {
				t.Errorf("browser request header %s leaked", k)
			}
		}
		want := gate.SignProxyRequest(key, "GET", "/status/", "alice", "owner", "1765346400")
		if got.header.Get(gate.HeaderSig) != want || got.header.Get(gate.HeaderAccount) != "alice" ||
			got.header.Get(gate.HeaderRole) != "owner" || got.header.Get(gate.HeaderTime) != "1765346400" {
			t.Error("upstream request lacks a valid owner signature")
		}
	default:
		t.Fatal("declared page did not reach upstream")
	}

	for _, tc := range []struct {
		method, path, dest string
		status             int
	}{
		{"GET", "/ui/demo/", "script", http.StatusForbidden},
		{"GET", "/ui/demo/", "serviceworker", http.StatusForbidden},
		{"HEAD", "/ui/demo/", "", http.StatusMethodNotAllowed},
		{"POST", "/ui/demo/", "", http.StatusMethodNotAllowed},
		{"GET", "/ui/demo/api/something", "", http.StatusNotFound},
		{"GET", "/ui/demo//status/", "", http.StatusNotFound},
		{"GET", "/ui/demo/../gate/", "", http.StatusNotFound},
		{"GET", "/ui/demo/%2f", "", http.StatusNotFound},
		{"GET", "/ui/demo/%73tatus/", "", http.StatusNotFound},
		{"GET", "/ui/demo%2fother/", "", http.StatusNotFound},
		{"GET", "/%75i/demo/", "", http.StatusNotFound},
	} {
		if rec := request(tc.method, tc.path, tc.dest, true); rec.Code != tc.status {
			t.Errorf("%s %s (%s) = %d, want %d", tc.method, tc.path, tc.dest, rec.Code, tc.status)
		}
	}
	if len(seen) != 0 {
		t.Fatal("blocked request reached upstream")
	}

	for _, page := range []string{"redirect", "javascript"} {
		rec := request(http.MethodGet, "/ui/demo/"+page, "document", true)
		if rec.Code != http.StatusBadGateway || rec.Header().Get("Location") != "" || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("proxy accepted upstream %s: %d %v", page, rec.Code, rec.Header())
		}
	}
	if len(seen) != 2 {
		t.Fatalf("proxy unexpectedly followed a redirect, got %d upstream requests", len(seen))
	}
}
