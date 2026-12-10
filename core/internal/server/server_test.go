package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/catalog"
	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/instances"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

const (
	alicePassword    = "correct horse battery staple"
	aliceSnapshotPwd = "another long passphrase here"
)

type env struct {
	srv  *httptest.Server
	auth *auth.Service
	t    *testing.T
}

func newEnv(t *testing.T, web fs.FS) *env {
	t.Helper()
	return newEnvWith(t, web, nil)
}

func newEnvWith(t *testing.T, web fs.FS, comps Components) *env {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cheap := auth.Params{Memory: 1024, Time: 1, Threads: 1}
	svc := auth.NewService(st, auth.Config{PasswordParams: cheap, SnapshotParams: cheap})
	h := New(Config{
		Version:    "1.2.3",
		StartedAt:  time.Unix(1_765_000_000, 0),
		Web:        web,
		Auth:       svc,
		Limiter:    auth.NewLimiter(time.Now),
		Components: comps,
	})
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return &env{srv: srv, auth: svc, t: t}
}

// client returns a browser-like client with its own cookie jar.
func (e *env) client() *http.Client {
	c := *e.srv.Client() // a copy: the server hands out one shared client
	jar, _ := cookiejar.New(nil)
	c.Jar = jar
	return &c
}

type reply struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

func (e *env) do(c *http.Client, method, path string, body any, headers ...string) reply {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	r := reply{status: resp.StatusCode, header: resp.Header, raw: string(raw)}
	_ = json.Unmarshal(raw, &r.body)
	return r
}

func (e *env) register(c *http.Client) {
	e.t.Helper()
	code, err := e.auth.IssueSetupCode(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	r := e.do(c, "POST", "/api/setup", map[string]string{
		"code": code, "login": "alice", "password": alicePassword, "snapshot_password": aliceSnapshotPwd,
	})
	if r.status != http.StatusCreated {
		e.t.Fatalf("setup = %d %s", r.status, r.raw)
	}
}

func TestHealthIsPublicAndBare(t *testing.T) {
	e := newEnv(t, nil)
	r := e.do(e.client(), "GET", "/api/health", nil)
	if r.status != http.StatusOK || r.raw != "{\"status\":\"ok\"}\n" {
		t.Fatalf("health = %d %q", r.status, r.raw)
	}
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control = %q", r.header.Get("Cache-Control"))
	}
}

func TestSetupNeedsCodeAndWorksOnce(t *testing.T) {
	e := newEnv(t, nil)
	c := e.client()
	if r := e.do(c, "GET", "/api/session", nil); r.body["state"] != "setup" {
		t.Fatalf("state = %v", r.body)
	}

	form := map[string]string{"login": "alice", "password": alicePassword, "snapshot_password": aliceSnapshotPwd}
	if r := e.do(c, "POST", "/api/setup", form); r.status != http.StatusForbidden || r.body["error"] != "bad_code" {
		t.Fatalf("without code = %d %s", r.status, r.raw)
	}
	code, err := e.auth.IssueSetupCode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	form["code"] = "AAAA-AAAA-AAAA-AAAA"
	if r := e.do(c, "POST", "/api/setup", form); r.status != http.StatusForbidden {
		t.Fatalf("wrong code = %d %s", r.status, r.raw)
	}
	if r := e.do(c, "GET", "/api/session", nil); r.body["state"] != "setup" {
		t.Fatalf("owner appeared without the code: %v", r.body)
	}

	form["code"] = strings.ToLower(code)
	r := e.do(c, "POST", "/api/setup", form)
	if r.status != http.StatusCreated {
		t.Fatalf("setup = %d %s", r.status, r.raw)
	}
	cookie := r.header.Get("Set-Cookie")
	for _, part := range []string{CookieName + "=", "Path=/", "HttpOnly", "Secure", "SameSite=Strict", "Max-Age=7776000"} {
		if !strings.Contains(cookie, part) {
			t.Errorf("cookie %q lacks %q", cookie, part)
		}
	}
	if r := e.do(c, "GET", "/api/session", nil); r.body["state"] != "ok" {
		t.Fatalf("after setup state = %v", r.body)
	}

	if r := e.do(e.client(), "POST", "/api/setup", form); r.status != http.StatusConflict || r.body["error"] != "owner_exists" {
		t.Fatalf("second setup = %d %s", r.status, r.raw)
	}
}

func TestSetupValidation(t *testing.T) {
	e := newEnv(t, nil)
	code, _ := e.auth.IssueSetupCode(context.Background())
	r := e.do(e.client(), "POST", "/api/setup", map[string]string{
		"code": code, "login": "alice", "password": alicePassword, "snapshot_password": alicePassword,
	})
	if r.status != http.StatusBadRequest || r.body["error"] != "same_passwords" {
		t.Fatalf("same passwords = %d %s", r.status, r.raw)
	}
}

func TestSessionGuardsAPI(t *testing.T) {
	e := newEnv(t, nil)
	owner := e.client()
	e.register(owner)
	stranger := e.client()

	if r := e.do(stranger, "GET", "/api/session", nil); r.body["state"] != "login" {
		t.Fatalf("stranger state = %v", r.body)
	}
	for _, path := range []string{"/api/core", "/api/anything"} {
		if r := e.do(stranger, "GET", path, nil); r.status != http.StatusUnauthorized {
			t.Errorf("%s without session = %d", path, r.status)
		}
	}
	if r := e.do(owner, "GET", "/api/anything", nil); r.status != http.StatusNotFound {
		t.Errorf("unknown path with session = %d", r.status)
	}
	r := e.do(owner, "GET", "/api/core", nil)
	if r.status != http.StatusOK || r.body["version"] != "1.2.3" || r.body["started_at"] != "2025-12-06T05:46:40Z" {
		t.Fatalf("core = %d %s", r.status, r.raw)
	}
}

func TestLoginLogout(t *testing.T) {
	e := newEnv(t, nil)
	e.register(e.client())
	c := e.client()

	if r := e.do(c, "POST", "/api/login", map[string]string{"login": "alice", "password": "wrong password!"}); r.status != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d", r.status)
	}
	r := e.do(c, "POST", "/api/login", map[string]string{"login": "alice", "password": alicePassword})
	if r.status != http.StatusOK || r.body["account"].(map[string]any)["login"] != "alice" {
		t.Fatalf("login = %d %s", r.status, r.raw)
	}
	if r := e.do(c, "GET", "/api/core", nil); r.status != http.StatusOK {
		t.Fatalf("core after login = %d", r.status)
	}
	if r := e.do(c, "POST", "/api/logout", nil); r.status != http.StatusNoContent {
		t.Fatalf("logout = %d", r.status)
	}
	if r := e.do(c, "GET", "/api/core", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("core after logout = %d", r.status)
	}
}

func TestPasswordChangeAndLogoutAll(t *testing.T) {
	e := newEnv(t, nil)
	first := e.client()
	e.register(first)
	second := e.client()
	e.do(second, "POST", "/api/login", map[string]string{"login": "alice", "password": alicePassword})

	if r := e.do(first, "POST", "/api/password", map[string]string{"current": "wrong password!", "new": "a brand new passphrase"}); r.status != http.StatusForbidden {
		t.Fatalf("wrong current = %d %s", r.status, r.raw)
	}
	if r := e.do(first, "POST", "/api/password", map[string]string{"current": alicePassword, "new": "a brand new passphrase"}); r.status != http.StatusNoContent {
		t.Fatalf("change = %d %s", r.status, r.raw)
	}
	if r := e.do(second, "GET", "/api/core", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("other session after change = %d", r.status)
	}
	if r := e.do(first, "POST", "/api/logout-all", nil); r.status != http.StatusNoContent {
		t.Fatalf("logout-all = %d", r.status)
	}
	if r := e.do(first, "GET", "/api/core", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("after logout-all = %d", r.status)
	}
}

func TestBruteForcePause(t *testing.T) {
	e := newEnv(t, nil)
	e.register(e.client())
	c := e.client()
	bad := map[string]string{"login": "alice", "password": "wrong password!"}
	for i := range 5 {
		if r := e.do(c, "POST", "/api/login", bad); r.status != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d", i+1, r.status)
		}
	}
	r := e.do(c, "POST", "/api/login", map[string]string{"login": "alice", "password": alicePassword})
	if r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") == "" {
		t.Fatalf("sixth attempt = %d, Retry-After %q", r.status, r.header.Get("Retry-After"))
	}
}

func TestRejectsCrossOrigin(t *testing.T) {
	e := newEnv(t, nil)
	r := e.do(e.client(), "POST", "/api/login", map[string]string{"login": "alice", "password": alicePassword},
		"Sec-Fetch-Site", "cross-site")
	if r.status != http.StatusForbidden || r.body["error"] != "cross_origin" {
		t.Fatalf("cross-site = %d %s", r.status, r.raw)
	}
	r = e.do(e.client(), "POST", "/api/login", map[string]string{"login": "alice", "password": alicePassword},
		"Origin", "https://evil.example.com")
	if r.status != http.StatusForbidden {
		t.Fatalf("foreign origin = %d %s", r.status, r.raw)
	}
}

func TestRequiresJSON(t *testing.T) {
	e := newEnv(t, nil)
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/login", strings.NewReader("login=alice"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := e.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("form body = %d", resp.StatusCode)
	}
}

func TestStaticAndFallback(t *testing.T) {
	web := fstest.MapFS{
		"index.html":       {Data: []byte("<!doctype html><title>AlterMe</title><div id=\"root\"></div>")},
		"assets/app-1.js":  {Data: []byte("console.log(1)")},
		"favicon.svg":      {Data: []byte("<svg/>")},
		"assets/style.css": {Data: []byte("body{}")},
	}
	e := newEnv(t, web)
	c := e.client()

	for _, path := range []string{"/", "/health", "/settings/password", "/index.html"} {
		r := e.do(c, "GET", path, nil)
		if r.status != http.StatusOK || !strings.Contains(r.raw, "id=\"root\"") {
			t.Errorf("%s = %d %q", path, r.status, r.raw)
		}
		if r.header.Get("Cache-Control") != "no-cache" {
			t.Errorf("%s cache-control = %q", path, r.header.Get("Cache-Control"))
		}
	}
	r := e.do(c, "GET", "/assets/app-1.js", nil)
	if r.status != http.StatusOK || r.raw != "console.log(1)" || !strings.Contains(r.header.Get("Cache-Control"), "immutable") {
		t.Fatalf("asset = %d %q %q", r.status, r.raw, r.header.Get("Cache-Control"))
	}
	if r := e.do(c, "POST", "/", nil); r.status != http.StatusMethodNotAllowed {
		t.Fatalf("POST / = %d", r.status)
	}
}

func TestNoticeWithoutWebBuild(t *testing.T) {
	e := newEnv(t, fstest.MapFS{})
	r := e.do(e.client(), "GET", "/", nil)
	if r.status != http.StatusOK || !strings.Contains(r.raw, "не собран") {
		t.Fatalf("status = %d, body = %q", r.status, r.raw)
	}
}

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t, nil)
	r := e.do(e.client(), "GET", "/api/health", nil)
	for name, want := range map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "no-referrer",
		"Content-Security-Policy": csp,
	} {
		if got := r.header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if r.header.Get("Strict-Transport-Security") != "" {
		t.Error("HSTS set with a self-signed certificate")
	}
}

type fakeComponents struct{ limit, before int }

func (f *fakeComponents) Statuses() []system.Status {
	return []system.Status{
		{Name: "docker", State: system.StateRunning, Health: system.HealthHealthy},
		{Name: "nats", State: system.StateRestarting, Health: system.HealthUnknown, Message: "повторный запуск через 1s"},
	}
}

func (f *fakeComponents) Events(_ context.Context, limit int, before int64) ([]store.ComponentEvent, error) {
	f.limit, f.before = limit, int(before)
	code := 137
	return []store.ComponentEvent{{ID: 7, At: time.Unix(1_800_000_000, 0).UTC(), Component: "nats", Kind: "exited", ExitCode: &code}}, nil
}

func TestComponents(t *testing.T) {
	comps := &fakeComponents{}
	e := newEnvWith(t, nil, comps)
	for _, path := range []string{"/api/components", "/api/components/events"} {
		if r := e.do(e.client(), "GET", path, nil); r.status != http.StatusUnauthorized {
			t.Errorf("%s without session = %d", path, r.status)
		}
	}
	c := e.client()
	e.register(c)

	r := e.do(c, "GET", "/api/components", nil)
	list, _ := r.body["components"].([]any)
	if r.status != http.StatusOK || len(list) != 2 {
		t.Fatalf("components = %d %s", r.status, r.raw)
	}
	if nats, _ := list[1].(map[string]any); nats["state"] != "restarting" || nats["name"] != "nats" {
		t.Fatalf("nats = %v", list[1])
	}

	r = e.do(c, "GET", "/api/components/events?limit=10&before=99", nil)
	evs, _ := r.body["events"].([]any)
	if r.status != http.StatusOK || len(evs) != 1 || comps.limit != 10 || comps.before != 99 {
		t.Fatalf("events = %d %s (limit %d before %d)", r.status, r.raw, comps.limit, comps.before)
	}
	ev, _ := evs[0].(map[string]any)
	if ev["kind"] != "exited" || ev["exit_code"] != float64(137) || ev["at"] != "2027-01-15T08:00:00Z" {
		t.Fatalf("event = %v", ev)
	}
	for _, q := range []string{"limit=0", "limit=500", "limit=x", "before=-1"} {
		if r := e.do(c, "GET", "/api/components/events?"+q, nil); r.status != http.StatusBadRequest {
			t.Errorf("%s = %d", q, r.status)
		}
	}

	// Without a supervisor the lists are empty, not an error.
	bare := newEnv(t, nil)
	bc := bare.client()
	bare.register(bc)
	if r := bare.do(bc, "GET", "/api/components", nil); r.status != http.StatusOK || r.raw != "{\"components\":[]}\n" {
		t.Fatalf("bare components = %d %q", r.status, r.raw)
	}
}

type fakeCatalogSvc struct {
	mod        *manifest.Manifest
	refreshErr error
}

func (f *fakeCatalogSvc) Snapshot() catalog.Snapshot {
	return catalog.Snapshot{
		Source: "file:///index.json",
		Modules: []catalog.ModuleSummary{{
			ID: f.mod.ID, Name: f.mod.Name, Summary: f.mod.Summary, Kind: f.mod.Kind, Versions: []string{f.mod.Version},
		}},
	}
}

func (f *fakeCatalogSvc) Refresh(context.Context) error { return f.refreshErr }

func (f *fakeCatalogSvc) Find(id, version string) (*manifest.Manifest, bool) {
	if id == f.mod.ID && version == f.mod.Version {
		return f.mod, true
	}
	return nil, false
}

type fakeInstancesSvc struct {
	installed  bool
	restarted  bool
	lastSecret map[string]string
	lastTail   int
}

func (f *fakeInstancesSvc) DefaultName(context.Context, string) (string, error) {
	return "demo-2", nil
}

func (f *fakeInstancesSvc) Install(_ context.Context, req instances.InstallRequest) (instances.Summary, error) {
	if req.Name == "bad-cfg" {
		return instances.Summary{}, &instances.ConfigError{Fields: []manifest.FieldError{{Path: "/port", Message: "minimum 1"}}}
	}
	if req.Name == "taken" {
		return instances.Summary{}, instances.ErrNameTaken
	}
	f.installed = true
	return instances.Summary{Name: req.Name, Module: req.Module, Version: req.Version, Phase: "installing", Desired: "running", State: "starting", Status: "installing"}, nil
}

func (f *fakeInstancesSvc) List(context.Context) ([]instances.Summary, error) {
	if !f.installed {
		return []instances.Summary{}, nil
	}
	return []instances.Summary{{Name: "demo", Module: "demo", Version: "1.0.0", Phase: "ready", Desired: "running", State: "running", Status: "ok"}}, nil
}

func (f *fakeInstancesSvc) Get(_ context.Context, name string) (instances.Detail, error) {
	if name != "demo" || !f.installed {
		return instances.Detail{}, instances.ErrInstanceNotFound
	}
	return instances.Detail{
		Summary: instances.Summary{Name: "demo", Module: "demo", Version: "1.0.0", Phase: "ready", Desired: "running", State: "running", Status: "ok"},
		Checks:  []instances.Check{{Name: "db", Status: "ok"}},
		Config:  map[string]any{"greeting": "hi"},
		Secrets: []instances.SecretState{{Key: "token", Title: "Токен", Set: true}},
		Rights:  []manifest.Line{{Kind: "data", Text: "Данные пользователя не читает"}},
	}, nil
}

func (f *fakeInstancesSvc) UpdateConfig(_ context.Context, name string, _ map[string]any) (bool, error) {
	if name != "demo" {
		return false, instances.ErrInstanceNotFound
	}
	return f.restarted, nil
}

func (f *fakeInstancesSvc) UpdateSecrets(_ context.Context, name string, sec map[string]string) error {
	if name != "demo" {
		return instances.ErrInstanceNotFound
	}
	f.lastSecret = sec
	return nil
}

func (f *fakeInstancesSvc) UpdateServiceSpheres(context.Context, string, []string) error {
	return nil
}

func (f *fakeInstancesSvc) GateSpheres(context.Context) ([]gate.Sphere, error) {
	return []gate.Sphere{{ID: "work", Title: "Работа"}}, nil
}

func (f *fakeInstancesSvc) StartInstance(context.Context, string) error { return nil }
func (f *fakeInstancesSvc) StopInstance(context.Context, string) error  { return nil }

func (f *fakeInstancesSvc) Remove(_ context.Context, name, confirm string) error {
	if confirm != name {
		return instances.ErrBadConfirm
	}
	f.installed = false
	return nil
}

func (f *fakeInstancesSvc) Logs(_ context.Context, name string, tail int) (string, error) {
	if name != "demo" {
		return "", instances.ErrInstanceNotFound
	}
	f.lastTail = tail
	return "line1\nline2\n", nil
}

func TestCatalogAndInstancesAPI(t *testing.T) {
	mod, err := manifest.ParseYAML([]byte(`manifest: 1
id: demo
version: 1.0.0
name: Demo
summary: Test
kind: other
license: Apache-2.0
image: ghcr.io/example/demo
instances: many
data: {access: none}
secrets:
  - {key: token, title: Токен}
`))
	if err != nil {
		t.Fatal(err)
	}
	cat := &fakeCatalogSvc{mod: mod}
	inst := &fakeInstancesSvc{}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cheap := auth.Params{Memory: 1024, Time: 1, Threads: 1}
	svc := auth.NewService(st, auth.Config{PasswordParams: cheap, SnapshotParams: cheap})
	srv := httptest.NewTLSServer(New(Config{
		Version: "1.0", StartedAt: time.Now(), Auth: svc, Limiter: auth.NewLimiter(time.Now), Catalog: cat, Instances: inst,
	}))
	t.Cleanup(srv.Close)
	e := &env{srv: srv, auth: svc, t: t}

	if r := e.do(e.client(), "GET", "/api/catalog", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("unauth catalog = %d", r.status)
	}

	c := e.client()
	e.register(c)

	if r := e.do(c, "GET", "/api/catalog", nil); r.status != http.StatusOK || len(r.body["modules"].([]any)) != 1 {
		t.Fatalf("catalog = %d %s", r.status, r.raw)
	}
	cat.refreshErr = errors.New("network down")
	if r := e.do(c, "POST", "/api/catalog/refresh", nil); r.status != http.StatusBadGateway {
		t.Fatalf("refresh error = %d", r.status)
	}
	cat.refreshErr = nil
	if r := e.do(c, "POST", "/api/catalog/refresh", nil); r.status != http.StatusOK {
		t.Fatalf("refresh = %d", r.status)
	}
	r := e.do(c, "GET", "/api/catalog/demo/1.0.0", nil)
	if r.status != http.StatusOK || r.body["default_name"] != "demo-2" || r.body["rights_sha256"] == "" {
		t.Fatalf("catalog version = %d %s", r.status, r.raw)
	}
	if r := e.do(c, "GET", "/api/catalog/demo/9.9.9", nil); r.status != http.StatusNotFound {
		t.Fatalf("missing version = %d", r.status)
	}

	// ConfigError carries field paths.
	r = e.do(c, "POST", "/api/instances", map[string]any{"module": "demo", "version": "1.0.0", "name": "bad-cfg"})
	if r.status != http.StatusBadRequest || r.body["error"] != "invalid_config" || len(r.body["fields"].([]any)) != 1 {
		t.Fatalf("invalid config = %d %s", r.status, r.raw)
	}
	if r := e.do(c, "POST", "/api/instances", map[string]any{"module": "demo", "version": "1.0.0", "name": "taken"}); r.status != http.StatusConflict {
		t.Fatalf("conflict = %d", r.status)
	}
	if r := e.do(c, "POST", "/api/instances", map[string]any{"module": "demo", "version": "1.0.0", "name": "demo"}); r.status != http.StatusAccepted {
		t.Fatalf("install = %d %s", r.status, r.raw)
	}

	if r := e.do(c, "GET", "/api/instances/demo", nil); r.status != http.StatusOK || r.body["status"] != "ok" {
		t.Fatalf("get = %d %s", r.status, r.raw)
	}
	if r := e.do(c, "PUT", "/api/instances/demo/config", map[string]any{"config": map[string]any{"a": 1}}); r.status != http.StatusOK {
		t.Fatalf("config = %d %s", r.status, r.raw)
	}
	if r := e.do(c, "PUT", "/api/instances/demo/secrets", map[string]string{"token": "v1"}); r.status != http.StatusNoContent || inst.lastSecret["token"] != "v1" {
		t.Fatalf("secrets = %d %s", r.status, r.raw)
	}
	if r := e.do(c, "POST", "/api/instances/demo/stop", nil); r.status != http.StatusNoContent {
		t.Fatalf("stop = %d", r.status)
	}
	if r := e.do(c, "POST", "/api/instances/demo/start", nil); r.status != http.StatusNoContent {
		t.Fatalf("start = %d", r.status)
	}
	if r := e.do(c, "GET", "/api/instances/demo/logs?tail=50", nil); r.status != http.StatusOK || inst.lastTail != 50 {
		t.Fatalf("logs = %d %s", r.status, r.raw)
	}
	if r := e.do(c, "GET", "/api/instances/demo/logs?tail=99999", nil); r.status != http.StatusBadRequest {
		t.Fatalf("bad tail = %d", r.status)
	}
	if r := e.do(c, "DELETE", "/api/instances/demo", map[string]string{"confirm": "wrong"}); r.status != http.StatusBadRequest {
		t.Fatalf("bad confirm = %d", r.status)
	}
	if r := e.do(c, "DELETE", "/api/instances/demo", map[string]string{"confirm": "demo"}); r.status != http.StatusNoContent {
		t.Fatalf("delete = %d", r.status)
	}
}
