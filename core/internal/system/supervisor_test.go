package system

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"

	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/dockerproxy"
	"github.com/poznik/alterme/core/internal/store"
)

type fakeContainer struct {
	labels   map[string]string
	status   container.ContainerState
	exitCode int
}

// fakeDocker keeps containers, networks and volumes in memory.
type fakeDocker struct {
	mu         sync.Mutex
	down       bool
	containers map[string]*fakeContainer
	networks   map[string]network.Inspect
	connected  map[string][]string
	volumes    map[string]bool
	images     map[string]bool
	pulls      int
	creates    int
	restarts   int
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		containers: map[string]*fakeContainer{},
		networks:   map[string]network.Inspect{},
		connected:  map[string][]string{},
		volumes:    map[string]bool{},
		images:     map[string]bool{},
	}
}

var errDown = errors.New("connection refused")

func notFound() error { return &docker.Error{Status: 404, Message: "no such object"} }

func (f *fakeDocker) Ping(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return errDown
	}
	return nil
}

func (f *fakeDocker) ImageExists(_ context.Context, ref string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.images[ref], nil
}

func (f *fakeDocker) ImagePull(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls++
	f.images[ref] = true
	return nil
}

func (f *fakeDocker) NetworkInspect(_ context.Context, name string) (network.Inspect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.networks[name]
	if !ok {
		return network.Inspect{}, notFound()
	}
	return n, nil
}

func (f *fakeDocker) NetworkCreate(_ context.Context, req network.CreateRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networks[req.Name] = network.Inspect{Network: network.Network{Name: req.Name, Internal: req.Internal, Labels: req.Labels}}
	return nil
}

func (f *fakeDocker) NetworkConnect(_ context.Context, name, cname string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected[cname] = append(f.connected[cname], name)
	return nil
}

func (f *fakeDocker) VolumeCreate(_ context.Context, req volume.CreateRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes[req.Name] = true
	return nil
}

func (f *fakeDocker) ContainerList(context.Context, map[string]string) ([]container.Summary, error) {
	return nil, nil
}

func (f *fakeDocker) ContainerInspect(_ context.Context, name string) (container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return container.InspectResponse{}, notFound()
	}
	return container.InspectResponse{
		Name:   "/" + name,
		Config: &container.Config{Labels: c.labels},
		State: &container.State{
			Status:    c.status,
			Running:   c.status == container.StateRunning,
			ExitCode:  c.exitCode,
			StartedAt: "2026-12-10T10:00:00Z",
		},
	}, nil
}

func (f *fakeDocker) ContainerCreate(_ context.Context, name string, req container.CreateRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[name]; ok {
		return "", &docker.Error{Status: 409, Message: "name in use"}
	}
	f.creates++
	f.containers[name] = &fakeContainer{labels: req.Labels, status: container.StateCreated}
	return "id-" + name, nil
}

func (f *fakeDocker) ContainerStart(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return notFound()
	}
	c.status = container.StateRunning
	return nil
}

func (f *fakeDocker) ContainerWait(context.Context, string) (int64, error) { return 0, nil }

func (f *fakeDocker) ContainerStop(_ context.Context, name string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return notFound()
	}
	c.status = container.StateExited
	return nil
}

func (f *fakeDocker) ContainerRestart(_ context.Context, name string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return notFound()
	}
	c.status = container.StateRunning
	f.restarts++
	return nil
}

func (f *fakeDocker) ContainerRemove(_ context.Context, name string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[name]; !ok {
		return notFound()
	}
	delete(f.containers, name)
	return nil
}

func (f *fakeDocker) Events(ctx context.Context, _ map[string]string, _ func(events.Message)) error {
	<-ctx.Done()
	return ctx.Err()
}

// kill stops a container the way docker kill does.
func (f *fakeDocker) kill(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[name]
	c.status, c.exitCode = container.StateExited, 137
}

func (f *fakeDocker) status(name string) container.ContainerState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.containers[name]; ok {
		return c.status
	}
	return ""
}

// fakeComponent is a component with a switchable check.
type fakeComponent struct {
	spec     string
	checkErr error
	prepared int
}

func (c *fakeComponent) Name() string      { return "nats" }
func (c *fakeComponent) Image() Image      { return NATSImage }
func (c *fakeComponent) Volumes() []string { return []string{"alterme-nats"} }
func (c *fakeComponent) Spec() container.CreateRequest {
	return container.CreateRequest{Config: &container.Config{Cmd: []string{c.spec}}, HostConfig: &container.HostConfig{}}
}
func (c *fakeComponent) Prepare(context.Context, bool) error { c.prepared++; return nil }
func (c *fakeComponent) BeforeCreate(context.Context) error  { return nil }
func (c *fakeComponent) Check(context.Context) error         { return c.checkErr }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func setup(t *testing.T) (*Supervisor, *fakeDocker, *fakeComponent, *clock, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	clk := &clock{t: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)}
	d := newFakeDocker()
	s := New(Config{Install: "alterme", Docker: d, Journal: st, Now: clk.now})
	c := &fakeComponent{spec: "v1"}
	s.Add(c)
	return s, d, c, clk, st
}

func kinds(t *testing.T, st *store.Store) []string {
	t.Helper()
	evs, err := st.ComponentEvents(context.Background(), 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(evs))
	for i, e := range evs {
		out[len(evs)-1-i] = e.Component + ":" + e.Kind // oldest first
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func state(s *Supervisor, name string) Status {
	for _, st := range s.Statuses() {
		if st.Name == name {
			return st
		}
	}
	return Status{}
}

func TestCreatesFromNothing(t *testing.T) {
	s, d, c, _, st := setup(t)
	ctx := context.Background()
	s.Reconcile(ctx)

	if n, ok := d.networks["alterme"]; !ok || !n.Internal || n.Labels[dockerproxy.LabelInstall] != "alterme" {
		t.Fatalf("network: %+v", d.networks)
	}
	if !d.volumes["alterme-nats"] || d.pulls != 1 {
		t.Fatalf("volumes %v, pulls %d", d.volumes, d.pulls)
	}
	if d.status("alterme-nats") != container.StateRunning {
		t.Fatalf("container: %v", d.status("alterme-nats"))
	}
	labels := d.containers["alterme-nats"].labels
	if labels[dockerproxy.LabelRole] != "system" || labels[dockerproxy.LabelComponent] != "nats" || labels[dockerproxy.LabelSpec] == "" {
		t.Fatalf("labels: %v", labels)
	}
	if got := kinds(t, st); !equal(got, []string{"nats:created"}) {
		t.Fatalf("journal: %v", got)
	}
	if got := state(s, "nats"); got.State != StateStarting {
		t.Fatalf("state: %+v", got)
	}
	s.CheckAll(ctx, true)
	if got := state(s, "nats"); got.State != StateRunning || got.Health != HealthHealthy {
		t.Fatalf("after check: %+v", got)
	}
	if got := state(s, DockerComponent); got.State != StateRunning {
		t.Fatalf("docker: %+v", got)
	}

	// A second pass changes nothing.
	s.Reconcile(ctx)
	if d.creates != 1 || len(kinds(t, st)) != 1 || c.prepared != 2 {
		t.Fatalf("second pass: creates %d, journal %v, prepared %d", d.creates, kinds(t, st), c.prepared)
	}
}

func TestKilledIsStartedAgain(t *testing.T) {
	s, d, _, clk, st := setup(t)
	ctx := context.Background()
	s.Reconcile(ctx)
	s.CheckAll(ctx, true)

	d.kill("alterme-nats")
	s.HandleEvent(events.Message{Type: events.ContainerEventType, Action: events.ActionDie,
		Actor: events.Actor{Attributes: map[string]string{dockerproxy.LabelComponent: "nats", "exitCode": "137"}}})
	if got := state(s, "nats"); got.State != StateRestarting {
		t.Fatalf("after die: %+v", got)
	}
	// The first pause is a second: nothing starts before it ends.
	s.Reconcile(ctx)
	if d.status("alterme-nats") != container.StateExited {
		t.Fatal("started before the pause ended")
	}
	clk.add(2 * time.Second)
	s.Reconcile(ctx)
	if d.status("alterme-nats") != container.StateRunning {
		t.Fatalf("not started again: %v", d.status("alterme-nats"))
	}
	// Our own start event is not an incident.
	s.HandleEvent(events.Message{Type: events.ContainerEventType, Action: events.ActionStart,
		Actor: events.Actor{Attributes: map[string]string{dockerproxy.LabelComponent: "nats"}}})

	want := []string{"nats:created", "nats:exited", "nats:restarted"}
	if got := kinds(t, st); !equal(got, want) {
		t.Fatalf("journal: %v, want %v", got, want)
	}
	evs, _ := st.ComponentEvents(ctx, 10, 0)
	if evs[1].ExitCode == nil || *evs[1].ExitCode != 137 {
		t.Fatalf("exit code not kept: %+v", evs[1])
	}
}

func TestStoppedWhileCoreWasDown(t *testing.T) {
	s, d, _, _, st := setup(t)
	ctx := context.Background()
	s.Reconcile(ctx)
	// No event: the core did not watch when it stopped.
	d.kill("alterme-nats")
	s.Reconcile(ctx)
	if d.status("alterme-nats") != container.StateRunning {
		t.Fatal("not started")
	}
	if got := kinds(t, st); !equal(got, []string{"nats:created", "nats:restarted"}) {
		t.Fatalf("journal: %v", got)
	}
}

func TestMissingAndChangedSpec(t *testing.T) {
	s, d, c, _, st := setup(t)
	ctx := context.Background()
	s.Reconcile(ctx)

	_ = d.ContainerRemove(ctx, "alterme-nats", true)
	s.Reconcile(ctx)
	if d.status("alterme-nats") != container.StateRunning {
		t.Fatal("missing container not created")
	}
	c.spec = "v2"
	s.Reconcile(ctx)
	if d.creates != 3 {
		t.Fatalf("creates %d, want 3", d.creates)
	}
	// The removal of ours ends with a die event that is no incident.
	s.HandleEvent(events.Message{Type: events.ContainerEventType, Action: events.ActionDie,
		Actor: events.Actor{Attributes: map[string]string{dockerproxy.LabelComponent: "nats", "exitCode": "0"}}})
	want := []string{"nats:created", "nats:missing", "nats:recreated", "nats:recreated"}
	if got := kinds(t, st); !equal(got, want) {
		t.Fatalf("journal: %v, want %v", got, want)
	}
}

func TestCrashLoopBacksOff(t *testing.T) {
	s, d, _, clk, st := setup(t)
	ctx := context.Background()
	s.Reconcile(ctx)
	die := events.Message{Type: events.ContainerEventType, Action: events.ActionDie,
		Actor: events.Actor{Attributes: map[string]string{dockerproxy.LabelComponent: "nats", "exitCode": "1"}}}

	var pauses []time.Duration
	for i := 0; i < failingCrashes; i++ {
		d.kill("alterme-nats")
		s.HandleEvent(die)
		s.mu.Lock()
		pauses = append(pauses, s.states["nats"].nextStart.Sub(clk.now()))
		s.mu.Unlock()
		clk.add(pauses[i] + time.Millisecond)
		s.Reconcile(ctx)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	for i := range want {
		if pauses[i] != want[i] {
			t.Fatalf("pauses %v, want %v", pauses, want)
		}
	}
	if got := state(s, "nats"); got.State != StateFailing {
		t.Fatalf("state: %+v", got)
	}
	failing := 0
	for _, k := range kinds(t, st) {
		if k == "nats:failing" {
			failing++
		}
	}
	if failing != 1 {
		t.Fatalf("failing recorded %d times: %v", failing, kinds(t, st))
	}
}

func TestDockerUnavailable(t *testing.T) {
	s, d, _, _, st := setup(t)
	ctx := context.Background()
	s.Reconcile(ctx)
	d.mu.Lock()
	d.down = true
	d.mu.Unlock()
	s.Reconcile(ctx)
	if got := state(s, DockerComponent); got.State != StateUnavailable {
		t.Fatalf("docker: %+v", got)
	}
	if got := state(s, "nats"); got.State != StateUnknown {
		t.Fatalf("nats: %+v", got)
	}
	d.mu.Lock()
	d.down = false
	d.mu.Unlock()
	s.Reconcile(ctx)
	want := []string{"nats:created", "docker:unavailable", "docker:available"}
	if got := kinds(t, st); !equal(got, want) {
		t.Fatalf("journal: %v, want %v", got, want)
	}
}

func TestUnhealthyAfterGrace(t *testing.T) {
	s, _, c, clk, st := setup(t)
	ctx := context.Background()
	s.Reconcile(ctx)
	c.checkErr = errors.New("нет ответа")
	s.CheckAll(ctx, true)
	if got := kinds(t, st); len(got) != 1 {
		t.Fatalf("incident during the start grace: %v", got)
	}
	clk.add(graceAfterRun + time.Second)
	s.CheckAll(ctx, true)
	c.checkErr = nil
	s.CheckAll(ctx, true)
	want := []string{"nats:created", "nats:unhealthy", "nats:healthy"}
	if got := kinds(t, st); !equal(got, want) {
		t.Fatalf("journal: %v, want %v", got, want)
	}
}

func TestDockerRestartIsRecorded(t *testing.T) {
	s, _, _, clk, st := setup(t)
	ctx := context.Background()
	s.Reconcile(ctx)
	clk.add(2 * time.Minute)
	s.HandleEvent(events.Message{Type: events.ContainerEventType, Action: events.ActionStart,
		Actor: events.Actor{Attributes: map[string]string{dockerproxy.LabelComponent: "nats"}}})
	s.HandleEvent(events.Message{Type: events.ContainerEventType, Action: events.ActionStart,
		Actor: events.Actor{Attributes: map[string]string{dockerproxy.LabelComponent: "other"}}})
	if got := kinds(t, st); !equal(got, []string{"nats:created", "nats:started"}) {
		t.Fatalf("journal: %v", got)
	}
}

// fakeModule is a module component that can be meant stopped.
type fakeModule struct {
	fakeComponent
	run  bool
	nets []string
}

func (m *fakeModule) Name() string      { return "mod-demo" }
func (m *fakeModule) Volumes() []string { return nil }
func (m *fakeModule) WantRunning() bool { return m.run }
func (m *fakeModule) Role() string      { return "module" }
func (m *fakeModule) ExtraLabels() map[string]string {
	return map[string]string{"alterme.instance": "demo"}
}
func (m *fakeModule) Grace() time.Duration    { return 2 * time.Minute }
func (m *fakeModule) ExtraNetworks() []string { return m.nets }

func TestModuleStartsStopsAndHidesFromComponents(t *testing.T) {
	s, d, _, clk, _ := setup(t)
	ctx := context.Background()
	m := &fakeModule{fakeComponent: fakeComponent{spec: "v1"}, run: false}
	s.Add(m)
	if err := s.ReconcileComponent(ctx, "mod-demo"); err != nil {
		t.Fatal(err)
	}
	if got := d.status("alterme-mod-demo"); got != "" {
		t.Fatalf("stopped module created: %q", got)
	}
	if st, _ := s.Status("mod-demo"); st.State != StateStopped {
		t.Fatalf("state %+v", st)
	}
	m.run = true
	if err := s.ReconcileComponent(ctx, "mod-demo"); err != nil {
		t.Fatal(err)
	}
	if d.status("alterme-mod-demo") != container.StateRunning {
		t.Fatal("module not started")
	}
	d.mu.Lock()
	labels := d.containers["alterme-mod-demo"].labels
	d.mu.Unlock()
	if labels["alterme.role"] != "module" || labels["alterme.instance"] != "demo" {
		t.Fatalf("labels %v", labels)
	}
	// A failed check within the grace of the module is no incident.
	m.checkErr = errors.New("нет пульса")
	clk.add(time.Minute)
	s.CheckAll(ctx, true)
	if st, _ := s.Status("mod-demo"); st.Health == HealthUnhealthy {
		t.Fatalf("unhealthy within grace: %+v", st)
	}
	m.run = false
	s.Reconcile(ctx)
	if d.status("alterme-mod-demo") != container.StateExited {
		t.Fatal("module not stopped")
	}
	for _, st := range s.Statuses() {
		if st.Name == "mod-demo" {
			t.Fatal("a module among the system components")
		}
	}
	if err := s.Restart(ctx, "mod-demo", "silent", "нет пульса"); err != nil || d.restarts != 1 {
		t.Fatalf("restart: %v %d", err, d.restarts)
	}
	s.Remove("mod-demo")
	if _, ok := s.Status("mod-demo"); ok {
		t.Fatal("removed module still known")
	}
}

func TestModuleExtraNetworksRecreatesOnChange(t *testing.T) {
	s, d, _, _, _ := setup(t)
	ctx := context.Background()
	m := &fakeModule{fakeComponent: fakeComponent{spec: "v1"}, run: true, nets: []string{"alterme-internet"}}
	s.Add(m)
	if err := s.ReconcileComponent(ctx, "mod-demo"); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	got := append([]string(nil), d.connected["alterme-mod-demo"]...)
	d.mu.Unlock()
	if !equal(got, []string{"alterme-internet"}) {
		t.Fatalf("connected: %v", got)
	}
	createsBefore := d.creates
	m.nets = nil
	if err := s.ReconcileComponent(ctx, "mod-demo"); err != nil {
		t.Fatal(err)
	}
	if d.creates != createsBefore+1 {
		t.Fatalf("expected recreate when ExtraNetworks changed, creates=%d before=%d", d.creates, createsBefore)
	}
}
