package uiproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/server"
)

func TestFormMatchesPythonVector(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	csrf := strings.Repeat("ab", 32)
	body := []byte("_csrf=" + csrf + "&name=A%20B")
	sig := gate.SignProxyRequest(key, "POST", "/sources", "alice", "owner", "2000000000")
	if got := signForm(key, sig, csrf, "home,study", body); got != "047f1e9b269b6a842102b65cd65acd2cbc2b7c96a34f5df60a732c69f887b8cf" {
		t.Fatalf("unexpected signature: %s", got)
	}
}

func TestOwnerForm(t *testing.T) {
	svc, session, now := moduleOwner(t)
	const origin = "https://example.com:8444"
	const page = "/ui/archive/sources"
	key := make([]byte, 32)
	calls := make(chan http.Header, 24)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Cookie") != "" || r.Header.Get("Origin") != "" {
			t.Error("unsafe request")
		}
		csrf := r.Header.Get("X-AlterMe-CSRF")
		ids := r.Header.Get("X-AlterMe-Spheres")
		sig := gate.SignProxyRequest(key, r.Method, r.URL.Path, "alice", "owner", "1765346400")
		if r.Header.Get(gate.HeaderSig) != sig || r.Header.Get("X-AlterMe-Form-Sig") != signForm(key, sig, csrf, ids, body) {
			t.Error("invalid signatures")
		}
		if r.Method == "POST" && (string(body) != "_csrf="+csrf+"&name=A%20B" || r.Header.Get("Content-Type") != formType) {
			t.Error("POST body or media type changed")
		}
		calls <- r.Header.Clone()
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(200)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	lookups := 0
	h := New(Config{
		Auth: svc, Now: func() time.Time { return now },
		Resolve: func(_ context.Context, name string) (Target, bool, error) {
			id := "demo"
			if name == "archive" {
				id = "raw"
			}
			return Target{
				URL: u, Key: key, ModuleID: id,
				Pages: []manifest.UIPage{{Path: "/sources", Form: true}, {Path: "/other", Form: true}},
				GateSpheres: func(context.Context) ([]gate.Sphere, error) {
					lookups++
					return []gate.Sphere{{ID: "home", Title: "Private title"}, {ID: "study"}}, nil
				},
			}, true, nil
		},
	})
	request := func(method, path, source, media, body string, status int) http.Header {
		t.Helper()
		req := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: server.CookieName, Value: session})
		req.Header.Set("X-AlterMe-Spheres", "fake")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if source != "" {
			req.Header.Set("Origin", source)
		}
		req.Header.Set("Content-Type", media)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d, want %d", method, path, rec.Code, status)
		}
		if status != 200 {
			if len(calls) != 0 {
				t.Fatal("blocked request reached module")
			}
			return nil
		}
		if rec.Header().Get("Content-Security-Policy") != formCSP+origin+path || rec.Header().Get("Referrer-Policy") != "same-origin" {
			t.Fatal("unexpected browser policy")
		}
		return <-calls
	}
	headers := request("GET", page, "", "", "", 200)
	token := headers.Get("X-AlterMe-CSRF")
	if token == "" || token == formToken("other", "archive", "/sources") || headers.Get("X-AlterMe-Spheres") != "home,study" {
		t.Fatal("missing or unbound form metadata")
	}
	data := "_csrf=" + token + "&name=A%20B"
	request("POST", page, origin, formType, data, 200)
	request("POST", page, "", formType, data, 403)
	request("POST", page, "https://example.net", formType, data, 403)
	request("POST", page, origin, "text/plain", data, 415)
	request("POST", page, origin, formType, "name=A", 403)
	request("POST", page, origin, formType, data+"&_csrf="+token, 403)
	request("POST", page, origin, formType, data+strings.Repeat("x", maxFormBytes), 413)
	request("POST", page+"?test", origin, formType, data, 400)
	request("GET", page+"?", "", "", "", 400)
	request("POST", "/ui/archive/%73ources", origin, formType, data, 404)
	for _, path := range []string{"/ui/raw/sources", "/ui/archive/other"} {
		request("POST", path, origin, formType, data, 403)
		if request("GET", path, "", "", "", 200).Get("X-AlterMe-Spheres") != "" {
			t.Fatal("spheres leaked outside raw sources")
		}
	}
	if lookups != 2 {
		t.Fatalf("unexpected sphere lookups: %d", lookups)
	}
}
