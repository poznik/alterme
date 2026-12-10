package dockerproxy

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

// fakeDocker answers inspect calls with labels and records what reached it.
type fakeDocker struct {
	mu   sync.Mutex
	seen []*http.Request
	body map[string]string // path -> body that reached Docker
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.seen = append(f.seen, r)
	f.body[r.URL.Path] = string(b)
	f.mu.Unlock()

	own := map[string]string{LabelInstall: "alterme"}
	other := map[string]string{LabelInstall: "elsewhere"}
	labels := func(name string) map[string]string {
		if strings.HasPrefix(name, "alterme") {
			return own
		}
		return other
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1.45")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && parts[0] == "containers" && len(parts) == 3 && parts[2] == "json":
		if parts[1] == "missing" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		state := "running"
		if strings.HasSuffix(parts[1], "-manifest") {
			state = "created"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Config": map[string]any{"Labels": labels(parts[1])},
			"State":  map[string]any{"Status": state},
		})
	case r.Method == http.MethodGet && (parts[0] == "networks" || parts[0] == "volumes") && len(parts) == 2:
		_ = json.NewEncoder(w).Encode(map[string]any{"Labels": labels(parts[1])})
	default:
		_, _ = w.Write([]byte("{}"))
	}
}

func (f *fakeDocker) reached(method, path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.seen {
		if r.Method == method && r.URL.Path == path {
			return true
		}
	}
	return false
}

func newTestProxy(t *testing.T) (*Proxy, *fakeDocker) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeDocker{body: map[string]string{}}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: fake}}
	srv.Start()
	t.Cleanup(srv.Close)
	return New("alterme", sock, nil), fake
}

func send(p *Proxy, method, target string, body any) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != nil {
		switch b := body.(type) {
		case string:
			rd = strings.NewReader(b)
		default:
			j, _ := json.Marshal(b)
			rd = strings.NewReader(string(j))
		}
	}
	r := httptest.NewRequest(method, "http://docker"+target, rd)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	return w
}

const pinned = "nats:2.15.3@sha256:6de28a10aa577754e6075e0471b4c9c700d62effc23ad62574f7302646210493"

// goodCreate is what the core sends to create NATS.
func goodCreate() container.CreateRequest {
	return container.CreateRequest{
		Config: &container.Config{
			Image:  pinned,
			User:   "65532:65532",
			Cmd:    []string{"-c", "/etc/nats/nats.conf"},
			Labels: map[string]string{LabelInstall: "alterme", LabelRole: "system", LabelComponent: "nats"},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    "alterme",
			RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges"},
			ReadonlyRootfs: true,
			Mounts: []mount.Mount{
				{Type: mount.TypeVolume, Source: "alterme-nats", Target: "/data"},
				{Type: mount.TypeVolume, Source: "alterme-nats-conf", Target: "/etc/nats", ReadOnly: true},
				{Type: mount.TypeTmpfs, Target: "/tmp"},
			},
		},
	}
}

func TestCreateAllowed(t *testing.T) {
	p, fake := newTestProxy(t)
	w := send(p, http.MethodPost, "/v1.45/containers/create?name=alterme-nats", goodCreate())
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if !fake.reached(http.MethodPost, "/v1.45/containers/create") {
		t.Fatal("create did not reach Docker")
	}
	// Docker gets the re-encoded value that was checked.
	var got container.CreateRequest
	if err := json.Unmarshal([]byte(fake.body["/v1.45/containers/create"]), &got); err != nil {
		t.Fatal(err)
	}
	if got.Image != pinned || got.HostConfig.Privileged {
		t.Fatalf("forwarded body: %+v", got)
	}
}

func TestCreateRefused(t *testing.T) {
	cases := map[string]func(*container.CreateRequest){
		"privileged": func(r *container.CreateRequest) { r.HostConfig.Privileged = true },
		"cap add":    func(r *container.CreateRequest) { r.HostConfig.CapAdd = []string{"SYS_ADMIN"} },
		"binds":      func(r *container.CreateRequest) { r.HostConfig.Binds = []string{"/:/host"} },
		"bind mount": func(r *container.CreateRequest) {
			r.HostConfig.Mounts = []mount.Mount{{Type: mount.TypeBind, Source: "/", Target: "/host"}}
		},
		"foreign volume": func(r *container.CreateRequest) { r.HostConfig.Mounts[0].Source = "other-data" },
		"pid host":       func(r *container.CreateRequest) { r.HostConfig.PidMode = "host" },
		"network host":   func(r *container.CreateRequest) { r.HostConfig.NetworkMode = "host" },
		"network of another container": func(r *container.CreateRequest) {
			r.HostConfig.NetworkMode = "container:alterme-core"
		},
		"userns host": func(r *container.CreateRequest) { r.HostConfig.UsernsMode = "host" },
		"port":        func(r *container.CreateRequest) { r.HostConfig.PublishAllPorts = true },
		"device": func(r *container.CreateRequest) {
			r.HostConfig.Devices = []container.DeviceMapping{{PathOnHost: "/dev/sda"}}
		},
		"seccomp unconfined": func(r *container.CreateRequest) { r.HostConfig.SecurityOpt = []string{"seccomp=unconfined"} },
		"unmasked paths":     func(r *container.CreateRequest) { r.HostConfig.MaskedPaths = []string{} },
		"sysctl":             func(r *container.CreateRequest) { r.HostConfig.Sysctls = map[string]string{"kernel.x": "1"} },
		"foreign label":      func(r *container.CreateRequest) { r.Labels[LabelInstall] = "elsewhere" },
		"core role":          func(r *container.CreateRequest) { r.Labels[LabelRole] = "core" },
		"image by tag":       func(r *container.CreateRequest) { r.Image = "nats:latest" },
		"volume driver config": func(r *container.CreateRequest) {
			r.HostConfig.Mounts[0].VolumeOptions = &mount.VolumeOptions{DriverConfig: &mount.Driver{Name: "local"}}
		},
		"network bridge": func(r *container.CreateRequest) {
			r.NetworkingConfig = nil
			r.HostConfig.NetworkMode = "bridge"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p, fake := newTestProxy(t)
			req := goodCreate()
			mutate(&req)
			w := send(p, http.MethodPost, "/v1.45/containers/create?name=alterme-nats", req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status %d, want 403: %s", w.Code, w.Body)
			}
			if fake.reached(http.MethodPost, "/v1.45/containers/create") {
				t.Fatal("refused create reached Docker")
			}
		})
	}
}

func TestCreateRefusesUnknownFieldAndForeignName(t *testing.T) {
	p, _ := newTestProxy(t)
	b, _ := json.Marshal(goodCreate())
	withExtra := strings.Replace(string(b), `{`, `{"Futuristic":true,`, 1)
	if w := send(p, http.MethodPost, "/v1.45/containers/create?name=alterme-nats", withExtra); w.Code != http.StatusForbidden {
		t.Fatalf("unknown field: status %d", w.Code)
	}
	if w := send(p, http.MethodPost, "/v1.45/containers/create?name=nats", goodCreate()); w.Code != http.StatusForbidden {
		t.Fatalf("foreign name: status %d", w.Code)
	}
	if w := send(p, http.MethodPost, "/v1.45/containers/create?name=alterme-nats&exotic=1", goodCreate()); w.Code != http.StatusForbidden {
		t.Fatalf("unknown param: status %d", w.Code)
	}
}

func TestVolumeAndNetworkCreate(t *testing.T) {
	p, _ := newTestProxy(t)
	own := map[string]string{LabelInstall: "alterme"}
	cases := []struct {
		name   string
		path   string
		body   any
		status int
	}{
		{"volume", "/volumes/create", map[string]any{"Name": "alterme-nats", "Labels": own}, 200},
		{"volume bind trick", "/volumes/create", map[string]any{"Name": "alterme-x", "Labels": own,
			"DriverOpts": map[string]string{"type": "none", "o": "bind", "device": "/"}}, 403},
		{"volume foreign name", "/volumes/create", map[string]any{"Name": "data", "Labels": own}, 403},
		{"volume no label", "/volumes/create", map[string]any{"Name": "alterme-x"}, 403},
		{"network", "/networks/create", map[string]any{"Name": "alterme", "Driver": "bridge", "Internal": true, "Labels": own}, 200},
		{"network macvlan", "/networks/create", map[string]any{"Name": "alterme", "Driver": "macvlan", "Labels": own}, 403},
		{"network bridge name", "/networks/create", map[string]any{"Name": "alterme", "Labels": own,
			"Options": map[string]string{"com.docker.network.bridge.name": "docker0"}}, 403},
	}
	for _, c := range cases {
		if w := send(p, http.MethodPost, "/v1.45"+c.path, c.body); w.Code != c.status {
			t.Errorf("%s: status %d, want %d: %s", c.name, w.Code, c.status, w.Body)
		}
	}
}

func TestOwnership(t *testing.T) {
	p, fake := newTestProxy(t)
	cases := []struct {
		method, path string
		body         any
		status       int
	}{
		{"POST", "/containers/alterme-nats/start", nil, 200},
		{"POST", "/containers/alterme-nats/kill?signal=HUP", nil, 200},
		{"POST", "/containers/alterme-nats/wait", nil, 200},
		{"GET", "/containers/alterme-nats/json", nil, 200},
		{"DELETE", "/containers/alterme-nats?force=1", nil, 200},
		{"DELETE", "/containers/alterme-nats?v=1", nil, 403},
		{"POST", "/containers/postgres/stop", nil, 403},
		{"GET", "/containers/missing/json", nil, 404},
		{"GET", "/volumes/alterme-nats", nil, 200},
		{"GET", "/volumes/data", nil, 403},
		{"POST", "/networks/alterme/connect", map[string]string{"Container": "alterme-core"}, 200},
		{"POST", "/networks/alterme/connect", map[string]string{"Container": "web"}, 403},
		{"POST", "/networks/bridge/connect", map[string]string{"Container": "alterme-core"}, 403},
		{"DELETE", "/volumes/alterme-mod-demo", nil, 200},
		{"DELETE", "/volumes/data", nil, 403},
		{"DELETE", "/volumes/alterme-mod-demo?force=1", nil, 403},
		{"GET", "/containers/alterme-mod-demo/logs?stdout=1&stderr=1&tail=200", nil, 200},
		{"GET", "/containers/alterme-mod-demo/logs?follow=1", nil, 403},
		{"GET", "/containers/web/logs?stdout=1", nil, 403},
		{"GET", "/containers/alterme-mod-demo-manifest/archive?path=" + url.QueryEscape(ManifestPath), nil, 200},
		{"GET", "/containers/alterme-mod-demo/archive?path=" + url.QueryEscape(ManifestPath), nil, 403},
		{"GET", "/containers/alterme-mod-demo-manifest/archive?path=/etc/passwd", nil, 403},
		{"GET", "/containers/web-manifest/archive?path=" + url.QueryEscape(ManifestPath), nil, 403},
	}
	for _, c := range cases {
		var body any
		if c.body != nil {
			body = c.body
		}
		if w := send(p, c.method, "/v1.45"+c.path, body); w.Code != c.status {
			t.Errorf("%s %s: status %d, want %d: %s", c.method, c.path, w.Code, c.status, w.Body)
		}
	}
	if fake.reached("POST", "/v1.45/containers/postgres/stop") {
		t.Fatal("foreign stop reached Docker")
	}
}

func TestDeniedPaths(t *testing.T) {
	p, _ := newTestProxy(t)
	for _, c := range []struct{ method, path string }{
		{"POST", "/containers/alterme-nats/exec"},
		{"PUT", "/containers/alterme-nats/archive?path=/"},
		{"GET", "/containers/alterme-nats/archive?path=/"},
		{"POST", "/containers/alterme-nats/attach"},
		{"POST", "/build"},
		{"POST", "/commit"},
		{"GET", "/info"},
		{"POST", "/swarm/init"},
		{"POST", "/plugins/pull"},
		{"POST", "/containers/prune"},
		{"DELETE", "/networks/alterme"},
		{"POST", "/images/create?fromImage=nats&tag=latest"},
		{"POST", "/images/create?fromImage=nats:latest"},
		{"POST", "/images/create?fromSrc=http://example.com/x.tar"},
		{"PUT", "/containers/alterme-mod-demo-manifest/archive?path=" + url.QueryEscape(ManifestPath)},
		{"POST", "/containers/alterme-nats%2F..%2F..%2Finfo/start"},
	} {
		if w := send(p, c.method, "/v1.45"+c.path, nil); w.Code != http.StatusForbidden {
			t.Errorf("%s %s: status %d, want 403", c.method, c.path, w.Code)
		}
	}
	if w := send(p, "POST", "/v1.45/images/create?fromImage="+url.QueryEscape(pinned), nil); w.Code != http.StatusOK {
		t.Errorf("pinned pull: status %d: %s", w.Code, w.Body)
	}
}

func TestListAndEventsFiltered(t *testing.T) {
	p, fake := newTestProxy(t)
	f := url.QueryEscape(`{"label":{"alterme.role=system":true}}`)
	for _, target := range []string{"/v1.45/containers/json?all=1&filters=" + f, "/v1.45/events?filters=" + f, "/v1.45/containers/json"} {
		if w := send(p, http.MethodGet, target, nil); w.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", target, w.Code, w.Body)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, r := range fake.seen {
		var filters map[string]map[string]bool
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil {
			t.Fatalf("%s: filters: %v", r.URL, err)
		}
		if !filters["label"]["alterme.install=alterme"] {
			t.Errorf("%s: no installation filter: %v", r.URL.Path, filters)
		}
	}
	if len(fake.seen) != 3 {
		t.Fatalf("reached Docker %d times, want 3", len(fake.seen))
	}
}

func TestVolumeSubpath(t *testing.T) {
	p, _ := newTestProxy(t)
	for sub, want := range map[string]int{"demo": 200, "..": 403, "../alterme-core": 403, "/demo": 403, "a/b": 403} {
		req := goodCreate()
		req.HostConfig.Mounts = append(req.HostConfig.Mounts, mount.Mount{
			Type: mount.TypeVolume, Source: "alterme-instances", Target: "/run/alterme", ReadOnly: true,
			VolumeOptions: &mount.VolumeOptions{Subpath: sub},
		})
		if w := send(p, http.MethodPost, "/v1.45/containers/create?name=alterme-nats", req); w.Code != want {
			t.Errorf("subpath %q: status %d, want %d: %s", sub, w.Code, want, w.Body)
		}
	}
}
