package instances

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"
	"github.com/nats-io/nats.go"

	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

const testDigest = "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

type fakeDocker struct {
	mu           sync.Mutex
	images       map[string]string // ref -> user
	remoteImages map[string]string
	pulls        []string
	files        map[string][]byte // ref -> manifest yaml
	containers   map[string]container.CreateRequest
	running      map[string]bool
	volumes      map[string]bool
	networks     map[string]network.CreateRequest
	connected    map[string][]string
	restarts     int
	logs         map[string][]byte
	failStep     string
	createCalled int
	onStart      func(name string, req container.CreateRequest)
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		images:     map[string]string{},
		files:      map[string][]byte{},
		containers: map[string]container.CreateRequest{},
		running:    map[string]bool{},
		volumes:    map[string]bool{},
		networks:   map[string]network.CreateRequest{},
		connected:  map[string][]string{},
		logs:       map[string][]byte{},
	}
}

func notFound() error { return &docker.Error{Status: 404, Message: "not found"} }

func (f *fakeDocker) Ping(context.Context) error { return nil }

func (f *fakeDocker) ImageExists(_ context.Context, ref string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.images[ref]
	return ok, nil
}

func (f *fakeDocker) ImagePull(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls = append(f.pulls, ref)
	if f.failStep == "pull" {
		return errors.New("pull boom")
	}
	if user, ok := f.remoteImages[ref]; ok {
		f.images[ref] = user
	}
	if _, ok := f.images[ref]; !ok {
		return notFound()
	}
	return nil
}

func (f *fakeDocker) ImageUser(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.images[ref]
	if !ok {
		return "", notFound()
	}
	return u, nil
}

func (f *fakeDocker) NetworkInspect(_ context.Context, name string) (network.Inspect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.networks[name]
	if !ok {
		return network.Inspect{}, notFound()
	}
	return network.Inspect{Network: network.Network{Name: n.Name, Internal: n.Internal, Labels: n.Labels}}, nil
}

func (f *fakeDocker) NetworkCreate(_ context.Context, req network.CreateRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStep == "network" {
		return errors.New("network boom")
	}
	f.networks[req.Name] = req
	return nil
}

func (f *fakeDocker) NetworkConnect(_ context.Context, netName, cname string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected[cname] = append(f.connected[cname], netName)
	return nil
}

func (f *fakeDocker) VolumeCreate(_ context.Context, req volume.CreateRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStep == "volume" {
		return errors.New("volume boom")
	}
	f.volumes[req.Name] = true
	return nil
}

func (f *fakeDocker) VolumeRemove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.volumes[name] {
		return notFound()
	}
	delete(f.volumes, name)
	return nil
}

func (f *fakeDocker) ContainerList(context.Context, map[string]string) ([]container.Summary, error) {
	return nil, nil
}

func (f *fakeDocker) ContainerInspect(_ context.Context, name string) (container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req, ok := f.containers[name]
	if !ok {
		return container.InspectResponse{}, notFound()
	}
	st := container.StateExited
	if f.running[name] {
		st = container.StateRunning
	}
	return container.InspectResponse{
		Name:   "/" + name,
		Config: req.Config,
		State:  &container.State{Status: st, Running: f.running[name], StartedAt: "2026-12-10T10:00:00Z"},
	}, nil
}

func (f *fakeDocker) ContainerCreate(_ context.Context, name string, req container.CreateRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalled++
	if f.failStep == "create" && !strings.HasSuffix(name, "-manifest") && !strings.HasSuffix(name, "-init") {
		return "", errors.New("create boom")
	}
	f.containers[name] = req
	return "id-" + name, nil
}

func (f *fakeDocker) ContainerStart(_ context.Context, name string) error {
	f.mu.Lock()
	req, ok := f.containers[name]
	if !ok {
		f.mu.Unlock()
		return notFound()
	}
	f.running[name] = true
	hook := f.onStart
	f.mu.Unlock()
	if hook != nil {
		hook(name, req)
	}
	return nil
}

func (f *fakeDocker) ContainerStop(_ context.Context, name string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[name]; !ok {
		return notFound()
	}
	f.running[name] = false
	return nil
}

func (f *fakeDocker) ContainerRestart(_ context.Context, name string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[name]; !ok {
		return notFound()
	}
	f.restarts++
	f.running[name] = true
	return nil
}

func (f *fakeDocker) ContainerWait(context.Context, string) (int64, error) { return 0, nil }

func (f *fakeDocker) ContainerRemove(_ context.Context, name string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[name]; !ok {
		return notFound()
	}
	delete(f.containers, name)
	delete(f.running, name)
	delete(f.connected, name)
	return nil
}

func (f *fakeDocker) ContainerFile(_ context.Context, name, _ string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	req, ok := f.containers[name]
	if !ok {
		return nil, notFound()
	}
	b, ok := f.files[req.Config.Image]
	if !ok {
		return nil, notFound()
	}
	// Ensure tar helper code isn't needed in fakeDocker, return raw bytes directly.
	_ = tar.TypeReg
	return b, nil
}

func (f *fakeDocker) ContainerLogs(_ context.Context, name string, _ int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logs[name], nil
}

func (f *fakeDocker) Events(ctx context.Context, _ map[string]string, _ func(events.Message)) error {
	<-ctx.Done()
	return ctx.Err()
}

type fakeBus struct {
	mu      sync.Mutex
	applies int
	fail    bool
	permsFn func() map[string]manifest.Permissions
}

func (b *fakeBus) Apply(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail {
		return errors.New("nats apply boom")
	}
	b.applies++
	return nil
}

func (b *fakeBus) Core() (*nats.Conn, error) { return nil, errors.New("no nats in unit test") }
func (b *fakeBus) URL() string               { return "nats://alterme-nats:4222" }
func (b *fakeBus) SetPermissions(fn func() map[string]manifest.Permissions) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.permsFn = fn
}

type fakeCatalog struct {
	items map[string]*manifest.Manifest
}

func (c *fakeCatalog) Find(id, version string) (*manifest.Manifest, bool) {
	m, ok := c.items[id+"@"+version]
	return m, ok
}

func (c *fakeCatalog) Versions(id string) []*manifest.Manifest {
	var out []*manifest.Manifest
	for _, m := range c.items {
		if m.ID == id {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b *manifest.Manifest) int {
		cmp, _ := manifest.CompareSemver(b.Version, a.Version)
		return cmp
	})
	return out
}

func testManifest(t *testing.T, instancesMode, extraYAML string) (*manifest.Manifest, []byte) {
	t.Helper()
	yml := `manifest: 1
id: demo
version: 1.0.0
name: Demo
summary: Test module
kind: other
license: Apache-2.0
image: ghcr.io/example/alterme-demo
instances: ` + instancesMode + `
data: {access: none}
` + extraYAML
	m, err := manifest.ParseYAML([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	m.Image = m.Image + "@" + testDigest
	m.Raw["image"] = m.Image
	return m, []byte(yml)
}

func setupManager(t *testing.T, instancesMode, extraYAML string) (*Manager, *fakeDocker, *fakeBus, *store.Store, *manifest.Manifest) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	d := newFakeDocker()
	d.images[system.PostgresImage.Ref()] = "999:999"
	mod, ymlCopy := testManifest(t, instancesMode, extraYAML)
	d.images[mod.Image] = "10001:10001"
	d.files[mod.Image] = ymlCopy

	sup := system.New(system.Config{Install: "alterme", Docker: d, Journal: st})
	bus := &fakeBus{}
	cat := &fakeCatalog{items: map[string]*manifest.Manifest{mod.ID + "@" + mod.Version: mod}}
	mgr := NewManager(Config{
		Install:      "alterme",
		InstancesDir: t.TempDir(),
		Docker:       d,
		Store:        st,
		Supervisor:   sup,
		Bus:          bus,
		Catalog:      cat,
	})
	mgr.busUsage = emptyBusUsage
	mgr.ensureBus = func(context.Context, string, *manifest.Manifest) error { return nil }
	mgr.cleanupBus = func(context.Context, string, *manifest.Manifest) error { return nil }
	return mgr, d, bus, st, mod
}

func TestValidateConfigAndResources(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"greeting": map[string]any{"type": "string", "default": "привет", "minLength": 2},
			"port":     map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
		},
		"required":             []any{"port"},
		"additionalProperties": false,
	}
	got, err := ValidateConfig(schema, map[string]any{"port": 80})
	if err != nil || got["greeting"] != "привет" {
		t.Fatalf("valid config: %v %v", got, err)
	}

	_, err = ValidateConfig(schema, map[string]any{"greeting": "x", "port": 200})
	var ce *ConfigError
	if !errors.As(err, &ce) || len(ce.Fields) < 2 {
		t.Fatalf("expected ConfigError with field paths, got %v", err)
	}

	extSchema := map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"$ref": "https://example.com/a.json"}}}
	if _, err := ValidateConfig(extSchema, map[string]any{}); err == nil {
		t.Fatal("expected external $ref rejection")
	}

	for _, bad := range []string{"", "0", "0:0", "root", "1000:root"} {
		if _, err := ParseUser(bad); err == nil {
			t.Errorf("ParseUser(%q) expected error", bad)
		}
	}
	if u, err := ParseUser("1000"); err != nil || u != "1000:1000" {
		t.Fatalf("ParseUser(1000): %q %v", u, err)
	}

	mem, cpu, err := ParseResources(manifest.Resources{})
	if err != nil || mem != 256<<20 || cpu != 500_000_000 {
		t.Fatalf("default resources: %d %d %v", mem, cpu, err)
	}
	if _, _, err := ParseResources(manifest.Resources{Memory: "8G"}); err == nil {
		t.Fatal("expected memory limit error")
	}
	if _, _, err := ParseResources(manifest.Resources{CPU: 5}); err == nil {
		t.Fatal("expected cpu limit error")
	}
}

func TestInstallValidationAndDefaultName(t *testing.T) {
	extra := `
config:
  type: object
  properties:
    mode: {type: string, default: fast}
secrets:
  - {key: api_key, title: Ключ}
  - {key: session, title: Сессия, setup: login}
`
	mgr, _, _, st, mod := setupManager(t, "one", extra)
	ctx := context.Background()
	rights := manifest.RightsHash(manifest.Consent(mod))

	if _, err := mgr.Install(ctx, InstallRequest{Module: "missing", Version: "1.0.0", Name: "x", RightsSHA256: rights}); !errors.Is(err, ErrModuleNotFound) {
		t.Fatalf("missing module: %v", err)
	}
	if _, err := mgr.Install(ctx, InstallRequest{Module: "demo", Version: "1.0.0", Name: "Bad", RightsSHA256: rights}); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := mgr.Install(ctx, InstallRequest{Module: "demo", Version: "1.0.0", Name: "demo", Secrets: map[string]string{"api_key": "k"}, RightsSHA256: "wrong"}); !errors.Is(err, ErrRightsMismatch) {
		t.Fatalf("wrong rights: %v", err)
	}
	if _, err := mgr.Install(ctx, InstallRequest{Module: "demo", Version: "1.0.0", Name: "demo", RightsSHA256: rights}); !errors.Is(err, ErrMissingSecret) {
		t.Fatalf("missing required secret: %v", err)
	}
	if _, err := mgr.Install(ctx, InstallRequest{Module: "demo", Version: "1.0.0", Name: "demo", Secrets: map[string]string{"api_key": "k", "other": "x"}, RightsSHA256: rights}); !errors.Is(err, ErrInvalidSecret) {
		t.Fatalf("unknown secret: %v", err)
	}

	// Setup: login secret can be omitted at install time.
	sum, err := mgr.Install(ctx, InstallRequest{
		Module:       "demo",
		Version:      "1.0.0",
		Name:         "demo",
		Secrets:      map[string]string{"api_key": "k"},
		RightsSHA256: rights,
	})
	if err != nil || sum.Phase != store.PhaseInstalling {
		t.Fatalf("install: %+v %v", sum, err)
	}
	mgr.Wait()

	if name, err := mgr.DefaultName(ctx, "demo"); err != nil || name != "demo-2" {
		t.Fatalf("default name: %q %v", name, err)
	}
	if _, err := mgr.Install(ctx, InstallRequest{
		Module:       "demo",
		Version:      "1.0.0",
		Name:         "demo-2",
		Secrets:      map[string]string{"api_key": "k"},
		RightsSHA256: rights,
	}); !errors.Is(err, ErrSingleInstance) {
		t.Fatalf("single instance check: %v", err)
	}
	if rows, _ := st.Instances(ctx); len(rows) != 1 || rows[0].Phase != store.PhaseReady {
		t.Fatalf("stored instances: %+v", rows)
	}
}

func TestRestoredNeedsExplicitAckForCurrentID(t *testing.T) {
	ctx := t.Context()
	mgr, _, _, st, _ := setupManager(t, "many", "")
	now := time.Now().UTC()
	if err := st.AddInstance(ctx, store.Instance{
		Name: "demo", Module: "demo", Version: "1.0.0", Manifest: []byte("{}"),
		Phase: store.PhaseReady, Desired: store.DesiredRunning, Config: []byte("{}"),
		ConsentedAt: now, CreatedAt: now,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkAllReadyPendingRestored(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := st.Instance(ctx, "demo")
	if err != nil || r.RestoreID == "" {
		t.Fatalf("restore ID = %q, %v", r.RestoreID, err)
	}
	id := r.RestoreID
	pulse := &nats.Msg{Subject: "sys.demo.health", Data: []byte(`{"status":"ok"}`)}
	var calls int
	for i, tc := range []struct {
		status  string
		err     error
		replace bool
	}{
		{err: context.DeadlineExceeded},
		{},
		{status: "error"},
		{status: "ok", replace: true},
		{status: "ok"},
	} {
		want := `{"restore_id":"` + id + `"}`
		mgr.requestRestored = func(req context.Context, subject string, data []byte) (*nats.Msg, error) {
			calls++
			if calls != i+1 {
				t.Errorf("unexpected request %d on attempt %d", calls, i+1)
				return nil, nats.ErrDisconnected
			}
			if subject != "sys.demo.restored" || string(data) != want {
				t.Errorf("request = %s %s, want sys.demo.restored %s", subject, data, want)
			}
			if deadline, ok := req.Deadline(); !ok || time.Until(deadline) > 10*time.Second || time.Until(deadline) < 9*time.Second {
				t.Errorf("unexpected deadline %v", deadline)
			}
			// A second pulse while waiting must not trigger another request.
			mgr.handleHealthMsg(pulse)
			if tc.replace {
				if err := st.MarkAllReadyPendingRestored(ctx); err != nil {
					t.Error(err)
				}
			}
			reply := &nats.Msg{Header: nats.Header{}}
			if tc.status != "" {
				reply.Header.Set("alter-status", tc.status)
			}
			return reply, tc.err
		}
		mgr.handleHealthMsg(pulse)
		mgr.Wait()
		if tc.replace {
			next, err := st.Instance(ctx, "demo")
			if err != nil || next.RestoreID == "" || next.RestoreID == id {
				t.Fatalf("new restore ID = %q, %v", next.RestoreID, err)
			}
			id = next.RestoreID
		}
		pending := tc.status != "ok" || tc.replace
		rows, err := mgr.List(ctx)
		if err != nil || len(rows) != 1 || rows[0].PendingRestored != pending {
			t.Fatalf("summary after %+v = %+v, %v", tc, rows, err)
		}
		body, err := json.Marshal(rows)
		if err != nil || bytes.Contains(body, []byte(`"pending_restored"`)) != pending || bytes.Contains(body, []byte("restore_id")) {
			t.Fatalf("unexpected summary JSON %s, %v", body, err)
		}
	}
	mgr.handleHealthMsg(pulse)
	mgr.Wait()
	if calls != 5 {
		t.Fatalf("requests = %d, want 5", calls)
	}
	events, err := st.ComponentEvents(ctx, 10, 0)
	if err != nil || len(events) != 1 || events[0].Kind != system.KindRestored ||
		!strings.Contains(events[0].Message, "принял сигнал") {
		t.Fatalf("journal = %+v, %v", events, err)
	}
}

func TestRestoreWaitsForInstanceBusAndImage(t *testing.T) {
	ctx := t.Context()
	mgr, d, bus, st, mod := setupManager(t, "many", "")
	delete(d.images, mod.Image)
	raw, err := json.Marshal(mod.Raw)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := st.AddInstance(ctx, store.Instance{
		Name: "demo", Module: mod.ID, Version: mod.Version, Manifest: raw,
		Phase: store.PhaseReady, Desired: store.DesiredRunning, Config: []byte("{}"),
		RightsSHA256: "h", ConsentedAt: now, PendingRestored: true, CreatedAt: now,
	}, nil); err != nil {
		t.Fatal(err)
	}
	check := func(stage string, want bool) {
		t.Helper()
		mgr.syncReady(ctx)
		mgr.Wait()
		if _, ok := mgr.sup.Status(componentName("demo")); ok != want {
			t.Errorf("%s: registered = %v, want %v", stage, ok, want)
		}
	}
	check("missing user", false)
	u, err := natsconf.NewUser(natsconf.ModuleUser("demo"), natsconf.AccountApp, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutNATSUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	mgr.ensureBus = func(context.Context, string, *manifest.Manifest) error { return nats.ErrDisconnected }
	check("JetStream unavailable", false)
	if err := mgr.StartInstance(ctx, "demo"); !errors.Is(err, ErrBusy) {
		t.Errorf("manual start before bus readiness: %v", err)
	}
	mgr.ensureBus = func(context.Context, string, *manifest.Manifest) error { return nil }
	bus.fail = true
	check("permissions not applied", false)
	bus.fail = false
	check("image unavailable", false)
	if err := mgr.StartInstance(ctx, "demo"); !errors.Is(err, ErrBusy) {
		t.Errorf("manual start before image readiness: %v", err)
	}
	d.remoteImages = map[string]string{mod.Image: "10001:10001"}
	check("registry available", false)
	check("image ready", true)
	check("next tick", true)
	if !slices.Equal(d.pulls, []string{mod.Image, mod.Image}) {
		t.Errorf("pulls = %v, want one failed pull and one retry by digest", d.pulls)
	}
	if bus.applies != 1 {
		t.Fatalf("applied permissions %d times, want 1", bus.applies)
	}
	users, err := st.NATSUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Remove(ctx, "demo", "demo"); err != nil {
		t.Fatal(err)
	}
	mgr.ensureBus = func(context.Context, string, *manifest.Manifest) error {
		t.Fatal("recreated bus resources after removal")
		return nil
	}
	if mgr.syncComponent(ctx, "demo", users) {
		t.Fatal("stale sync registered a removed module")
	}
}

func TestRestoreSharesInFlightPull(t *testing.T) {
	mgr, d, _, _, mod := setupManager(t, "many", "")
	delete(d.images, mod.Image)
	// Block Docker until both requests are queued. Leave the registry
	// empty so a duplicate request cannot be hidden by a cache hit.
	d.mu.Lock()
	mgr.pullMissingImage(mod.Image)
	mgr.pullMissingImage(mod.Image)
	d.mu.Unlock()
	mgr.Wait()
	if !slices.Equal(d.pulls, []string{mod.Image}) {
		t.Fatalf("pulls = %v, want one shared pull", d.pulls)
	}
}

func TestSettingsDuringCoreRestart(t *testing.T) {
	ctx := t.Context()
	m, _, _, st, mod := setupManager(t, "many", `
config:
  type: object
  properties:
    greeting: {type: string, default: hi}
secrets:
  - {key: token, title: Токен}
`)
	if _, err := m.Install(ctx, InstallRequest{
		Module: mod.ID, Version: mod.Version, Name: "demo", Secrets: map[string]string{"token": "old"},
		RightsSHA256: manifest.RightsHash(manifest.Consent(mod)),
	}); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	dir := InstanceDir(m.instancesDir, "demo")
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	original := read("config.json")
	// A core restart loses supervisor state while the module keeps running.
	m.sup.Remove(componentName("demo"))
	for _, stage := range []string{"unregistered", "unknown"} {
		if stage == "unknown" {
			m.syncReady(ctx)
			if s, ok := m.sup.Status(componentName("demo")); !ok || s.State != system.StateUnknown {
				t.Fatalf("expected registered but not reconciled: %+v", s)
			}
		}
		if _, err := m.UpdateConfig(ctx, "demo", map[string]any{"greeting": "changed"}); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: config error = %v, want busy", stage, err)
		}
		if err := m.UpdateSecrets(ctx, "demo", map[string]string{"token": "new"}); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: secrets error = %v, want busy", stage, err)
		}
		row, err := st.Instance(ctx, "demo")
		if err != nil || string(row.Config) != original || read("config.json") != original {
			t.Errorf("%s: config changed before reconciliation", stage)
		}
		secrets, err := st.InstanceSecrets(ctx, "demo")
		if err != nil || string(secrets["token"]) != "old" || read("secrets/token") != "old" {
			t.Errorf("%s: secrets changed before reconciliation", stage)
		}
	}
	if err := m.StopInstance(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if restarted, err := m.UpdateConfig(ctx, "demo", map[string]any{"greeting": "changed"}); err != nil || restarted {
		t.Fatalf("save while stopped: restarted=%v err=%v", restarted, err)
	}
	if err := m.UpdateSecrets(ctx, "demo", map[string]string{"token": "new"}); err != nil || read("secrets/token") != "new" {
		t.Fatalf("save secrets while stopped: %v", err)
	}
}

func TestProvisionBusDuringReload(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first error
		want  error
		calls int
	}{
		{"reload no responders", errors.Join(errors.New("bucket"), nats.ErrNoResponders), nil, 2},
		{"reload js disabled", errors.Join(errors.New("consumer"), nats.ErrJetStreamNotEnabled), nil, 2},
		{"other error", nats.ErrAuthorization, nats.ErrAuthorization, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			m := &Manager{ensureBus: func(context.Context, string, *manifest.Manifest) error {
				calls++
				if calls == 1 {
					return tc.first
				}
				return nil
			}}
			if err := m.provisionBus(t.Context(), "demo", nil); !errors.Is(err, tc.want) || calls != tc.calls {
				t.Fatalf("provisionBus: %v after %d calls", err, calls)
			}
		})
	}
}

func TestInstallLifecycleAndRollback(t *testing.T) {
	extra := `
storage: {volume: true}
network: {internet: [example.com]}
config:
  type: object
  properties:
    greeting: {type: string, default: hi}
secrets:
  - {key: token, title: Токен}
`
	mgr, d, bus, st, mod := setupManager(t, "many", extra)
	ctx := context.Background()
	rights := manifest.RightsHash(manifest.Consent(mod))

	// Rollback on failure at manifest check, bus apply, volume create, container create.
	origYAML := d.files[mod.Image]
	d.files[mod.Image] = bytes.Replace(origYAML, []byte("instances: many"), []byte("instances: one"), 1)
	if _, err := mgr.Install(ctx, InstallRequest{Module: "demo", Version: "1.0.0", Name: "badman", Secrets: map[string]string{"token": "t"}, RightsSHA256: rights}); err != nil {
		t.Fatal(err)
	}
	mgr.Wait()
	if rows, _ := st.Instances(ctx); len(rows) != 0 {
		t.Fatalf("rollback failed on manifest mismatch: %+v", rows)
	}
	d.files[mod.Image] = origYAML

	for _, step := range []string{"bus", "volume", "create"} {
		bus.fail = step == "bus"
		d.failStep = step
		if _, err := mgr.Install(ctx, InstallRequest{Module: "demo", Version: "1.0.0", Name: "fail-" + step, Secrets: map[string]string{"token": "t"}, RightsSHA256: rights}); err != nil {
			t.Fatal(err)
		}
		mgr.Wait()
		if rows, _ := st.Instances(ctx); len(rows) != 0 {
			t.Fatalf("step %s left rows: %+v", step, rows)
		}
		if len(d.volumes) != 0 {
			t.Fatalf("step %s left volumes: %+v", step, d.volumes)
		}
		if users, _ := st.NATSUsers(ctx); len(users) != 0 {
			t.Fatalf("step %s left nats users: %+v", step, users)
		}
		if _, err := os.Stat(InstanceDir(mgr.instancesDir, "fail-"+step)); !os.IsNotExist(err) {
			t.Fatalf("step %s left files", step)
		}
	}
	bus.fail = false
	d.failStep = ""

	// Happy path install.
	if _, err := mgr.Install(ctx, InstallRequest{Module: "demo", Version: "1.0.0", Name: "demo", Secrets: map[string]string{"token": "abc"}, RightsSHA256: rights}); err != nil {
		t.Fatal(err)
	}
	mgr.Wait()
	if rows, _ := st.Instances(ctx); len(rows) != 1 || rows[0].Phase != store.PhaseReady {
		evs, _ := st.ComponentEvents(ctx, 10, 0)
		t.Fatalf("install did not complete: rows=%+v events=%+v", rows, evs)
	}

	// Verify sandbox container spec and internet network.
	d.mu.Lock()
	spec := d.containers["alterme-mod-demo"]
	nets := slices.Clone(d.connected["alterme-mod-demo"])
	d.mu.Unlock()
	if !spec.HostConfig.ReadonlyRootfs || !slices.Equal(spec.HostConfig.CapDrop, []string{"ALL"}) ||
		spec.HostConfig.PidsLimit == nil || *spec.HostConfig.PidsLimit != 256 {
		t.Fatalf("unexpected sandbox: %+v", spec.HostConfig)
	}
	if !slices.Equal(nets, []string{"alterme-internet"}) {
		t.Fatalf("internet network not connected: %v", nets)
	}

	// Verify runtime files.
	cfgBytes, err := os.ReadFile(filepath.Join(InstanceDir(mgr.instancesDir, "demo"), "config.json"))
	if err != nil || !strings.Contains(string(cfgBytes), `"greeting":"hi"`) {
		t.Fatalf("config.json: %q %v", cfgBytes, err)
	}
	secBytes, err := os.ReadFile(filepath.Join(InstanceDir(mgr.instancesDir, "demo"), "secrets", "token"))
	if err != nil || string(secBytes) != "abc" {
		t.Fatalf("secret file: %q %v", secBytes, err)
	}

	// Heartbeat updates Detail.
	b, _ := json.Marshal(pulsePayload{
		Status: "ok",
		Checks: []Check{{Name: "self", Status: "ok"}},
	})
	mgr.handleHealthMsg(&nats.Msg{Subject: "sys.demo.health", Data: b})
	det, err := mgr.Get(ctx, "demo")
	if err != nil || det.Status != "ok" || len(det.Checks) != 1 || len(det.Secrets) != 1 || !det.Secrets[0].Set {
		t.Fatalf("detail: %+v %v", det, err)
	}

	// Update config (bus unavailable -> restart) and update secrets -> restart.
	restarted, err := mgr.UpdateConfig(ctx, "demo", map[string]any{"greeting": "hello"})
	if err != nil || !restarted || d.restarts != 1 {
		t.Fatalf("update config: %v %v restarts=%d", restarted, err, d.restarts)
	}
	if err := mgr.UpdateSecrets(ctx, "demo", map[string]string{"token": "xyz"}); err != nil || d.restarts != 2 {
		t.Fatalf("update secrets: %v restarts=%d", err, d.restarts)
	}

	// Stop / Start / Logs / Remove.
	if err := mgr.StopInstance(ctx, "demo"); err != nil || d.running["alterme-mod-demo"] {
		t.Fatalf("stop: %v", err)
	}
	if err := mgr.StartInstance(ctx, "demo"); err != nil || !d.running["alterme-mod-demo"] {
		t.Fatalf("start: %v", err)
	}
	if err := mgr.Remove(ctx, "demo", "wrong"); !errors.Is(err, ErrBadConfirm) {
		t.Fatalf("bad confirm: %v", err)
	}
	if err := mgr.Remove(ctx, "demo", "demo"); err != nil {
		t.Fatal(err)
	}
	if rows, _ := st.Instances(ctx); len(rows) != 0 {
		t.Fatalf("instances left after remove: %+v", rows)
	}
	if len(d.volumes) != 0 || len(d.containers) != 0 {
		t.Fatalf("docker left after remove: vols=%v ctrs=%v", d.volumes, d.containers)
	}
}

func TestRecoverCleansInterrupted(t *testing.T) {
	mgr, _, _, st, mod := setupManager(t, "many", "")
	ctx := context.Background()
	now := time.Now().UTC()
	manBytes, _ := json.Marshal(mod.Raw)
	for _, tc := range []struct {
		name, phase string
	}{
		{"half-install", store.PhaseInstalling},
		{"half-remove", store.PhaseRemoving},
	} {
		if err := st.AddInstance(ctx, store.Instance{
			Name: tc.name, Module: mod.ID, Version: mod.Version, Manifest: manBytes,
			Phase: tc.phase, Desired: store.DesiredRunning, Config: []byte("{}"),
			RightsSHA256: "x", ConsentedAt: now, CreatedAt: now,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	mgr.recover(ctx)
	if rows, _ := st.Instances(ctx); len(rows) != 0 {
		t.Fatalf("interrupted instances left: %+v", rows)
	}
}

func TestSnapshotInstancesRunningStates(t *testing.T) {
	mgr, _, _, st, mod := setupManager(t, "many", "")
	ctx := context.Background()
	now := time.Now().UTC()
	manBytes, _ := json.Marshal(mod.Raw)

	for _, tc := range []struct {
		name    string
		desired string
	}{
		{"a-run", store.DesiredRunning},
		{"b-stop", store.DesiredStopped},
	} {
		if err := st.AddInstance(ctx, store.Instance{
			Name: tc.name, Module: mod.ID, Version: mod.Version, Manifest: manBytes,
			Phase: store.PhaseReady, Desired: tc.desired, Config: []byte("{}"),
			RightsSHA256: "x", ConsentedAt: now, CreatedAt: now,
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	user, err := natsconf.NewUser(natsconf.ModuleUser("a-run"), natsconf.AccountApp, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutNATSUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	// Before Supervisor reconciles (missing from Supervisor or StateUnknown), DesiredRunning stays true.
	list, err := mgr.snapshotInstances(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]bool{}
	for _, item := range list {
		byName[item.Name] = item.Running
		if (item.Name == "a-run" && item.NKey != user.PublicKey) || (item.Name == "b-stop" && item.NKey != "") {
			t.Errorf("unexpected public NKey for %s", item.Name)
		}
	}
	if !byName["a-run"] || byName["b-stop"] {
		t.Fatalf("unexpected pre-reconcile snapshot: %+v", byName)
	}

	// Registered in Supervisor with StateUnknown: still true until Supervisor reports actual state.
	comp, err := mgr.buildComponent("a-run", mod, "1000:1000", true)
	if err != nil {
		t.Fatal(err)
	}
	mgr.sup.Add(comp)
	list, err = mgr.snapshotInstances(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list {
		if item.Name == "a-run" && !item.Running {
			t.Fatalf("expected Running=true in StateUnknown, got %+v", item)
		}
	}

	// Reconciled as StateStopped even while DB Desired=running: snapshot reports Running=false.
	if err := st.SetInstanceDesired(ctx, "a-run", store.DesiredStopped); err != nil {
		t.Fatal(err)
	}
	if err := mgr.sup.ReconcileComponent(ctx, "mod-a-run"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetInstanceDesired(ctx, "a-run", store.DesiredRunning); err != nil {
		t.Fatal(err)
	}
	list, err = mgr.snapshotInstances(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list {
		if item.Name == "a-run" && item.Running {
			t.Fatalf("expected Running=false in StateStopped, got %+v", item)
		}
	}
}
