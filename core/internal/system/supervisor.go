// Package system keeps the system components of an installation running:
// the NATS bus and Postgres. It holds the desired state, brings Docker to it
// through the socket proxy, watches Docker events, checks the components and
// keeps an incident log for the Health page.
package system

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"

	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/dockerproxy"
	"github.com/poznik/alterme/core/internal/store"
)

// Docker is what the supervisor needs of the Engine API.
type Docker interface {
	Ping(ctx context.Context) error
	ImageExists(ctx context.Context, ref string) (bool, error)
	ImagePull(ctx context.Context, ref string) error
	NetworkInspect(ctx context.Context, name string) (network.Inspect, error)
	NetworkCreate(ctx context.Context, req network.CreateRequest) error
	NetworkConnect(ctx context.Context, name, containerName string) error
	VolumeCreate(ctx context.Context, req volume.CreateRequest) error
	ContainerList(ctx context.Context, labels map[string]string) ([]container.Summary, error)
	ContainerInspect(ctx context.Context, name string) (container.InspectResponse, error)
	ContainerCreate(ctx context.Context, name string, req container.CreateRequest) (string, error)
	ContainerStart(ctx context.Context, name string) error
	ContainerStop(ctx context.Context, name string, timeout time.Duration) error
	ContainerRestart(ctx context.Context, name string, timeout time.Duration) error
	ContainerWait(ctx context.Context, name string) (int64, error)
	ContainerRemove(ctx context.Context, name string, force bool) error
	Events(ctx context.Context, labels map[string]string, fn func(events.Message)) error
}

// Journal is the incident log.
type Journal interface {
	AddComponentEvent(ctx context.Context, e store.ComponentEvent) (int64, error)
	HasComponentEvents(ctx context.Context, component string) (bool, error)
	ComponentEvents(ctx context.Context, limit int, before int64) ([]store.ComponentEvent, error)
	DeleteComponentEventsBefore(ctx context.Context, t time.Time) (int64, error)
}

// Component is a system component the supervisor keeps running.
type Component interface {
	Name() string
	// Image is the image, pinned by digest.
	Image() Image
	// Volumes are the volumes the container mounts that the core creates.
	Volumes() []string
	// Spec is the container wanted, without the labels the supervisor adds.
	Spec() container.CreateRequest
	// Prepare runs on every pass before the container is looked at: it
	// writes the files the component reads. running says whether the
	// container runs now.
	Prepare(ctx context.Context, running bool) error
	// BeforeCreate runs right before the container is created.
	BeforeCreate(ctx context.Context) error
	// Check reports whether the running component works.
	Check(ctx context.Context) error
}

// Stoppable is a component that may be meant to stay stopped: a module the
// operator stopped.
type Stoppable interface {
	WantRunning() bool
}

// Roled is a component that is not a system one: a module. Its role and extra
// labels go on its container and volumes.
type Roled interface {
	Role() string
	ExtraLabels() map[string]string
}

// Graced is a component that takes longer to start than the checks wait.
type Graced interface {
	Grace() time.Duration
}

// Networked is a component attached to extra networks after creation,
// such as a module with internet access.
type Networked interface {
	ExtraNetworks() []string
}

// Detailed is a component that provides extra status fields for Health.
type Detailed interface {
	Details() any
}

// Component states shown on the Health page.
const (
	StateRunning     = "running"
	StateStarting    = "starting"
	StateRestarting  = "restarting"
	StateFailing     = "failing"
	StateStopped     = "stopped"
	StateUnknown     = "unknown"
	StateUnavailable = "unavailable" // Docker only
)

// Health of a running component.
const (
	HealthHealthy   = "healthy"
	HealthUnhealthy = "unhealthy"
	HealthUnknown   = "unknown"
)

// Kinds of incident log entries.
const (
	KindCreated        = "created"
	KindMissing        = "missing"
	KindRecreated      = "recreated"
	KindRestarted      = "restarted"
	KindStarted        = "started"
	KindExited         = "exited"
	KindOOM            = "oom"
	KindFailing        = "failing"
	KindUnhealthy      = "unhealthy"
	KindHealthy        = "healthy"
	KindReloaded       = "reloaded"
	KindReloadFailed   = "reload_failed"
	KindUnavailable    = "unavailable"
	KindAvailable      = "available"
	KindInstalled      = "installed"
	KindInstallFailed  = "install_failed"
	KindRemoved        = "removed"
	KindSilent         = "silent"
	KindConfigApplied  = "config_applied"
	KindCanaryOK       = "canary_ok"
	KindCanaryLeak     = "canary_leak"
	KindCanarySilent   = "canary_silent"
	KindUpdated        = "updated"
	KindUpdateFailed   = "update_failed"
	KindRolledBack     = "rolled_back"
	KindSnapshotCreate = "snapshot_created"
	KindSnapshotFail   = "snapshot_failed"
	KindRestored       = "restored"
)

// DockerComponent is the name of the Docker connection in states and the log.
const DockerComponent = "docker"

// Timing of the supervisor.
const (
	reconcileEvery = 30 * time.Second
	checkEvery     = 15 * time.Second
	checkSoonEvery = 5 * time.Second
	checkTimeout   = 5 * time.Second
	graceAfterRun  = 30 * time.Second // failed checks right after a start are not incidents
	crashWindow    = 10 * time.Minute
	failingCrashes = 5
	backoffFirst   = time.Second
	backoffMax     = 5 * time.Minute
	expectWindow   = time.Minute
	keepEvents     = 90 * 24 * time.Hour
)

// Status is the state of a component for the Health page.
type Status struct {
	Name      string     `json:"name"`
	State     string     `json:"state"`
	Health    string     `json:"health"`
	Image     string     `json:"image,omitempty"`
	Since     *time.Time `json:"since,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	Message   string     `json:"message,omitempty"`
	Details   any        `json:"details,omitempty"`
}

type compState struct {
	Status
	runningSince time.Time
	crashes      []time.Time
	nextStart    time.Time
	failingShown bool
	expectStart  time.Time // a start of ours is on its way: its event is no incident
	expectStop   time.Time // a stop or removal of ours is on its way
}

// Config holds what the supervisor needs.
type Config struct {
	Install string
	Docker  Docker
	Journal Journal
	Logger  *slog.Logger
	Now     func() time.Time
}

// Supervisor keeps the components running.
type Supervisor struct {
	cfg Config

	pass sync.Mutex // one pass over Docker at a time

	mu        sync.Mutex
	comps     []Component
	docker    Status
	states    map[string]*compState
	suspended map[string]bool
	coreImage atomic.Value

	wake chan struct{}
}

// New returns a supervisor; add components with Add before Run.
func New(cfg Config) *Supervisor {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Supervisor{
		cfg:       cfg,
		docker:    Status{Name: DockerComponent, State: StateUnknown, Health: HealthUnknown},
		states:    map[string]*compState{},
		suspended: map[string]bool{},
		wake:      make(chan struct{}, 1),
	}
}

// Add registers a component; a component of the same name is replaced.
func (s *Supervisor) Add(c Component) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, old := range s.comps {
		if old.Name() == c.Name() {
			s.comps[i] = c
			return
		}
	}
	s.comps = append(s.comps, c)
	s.states[c.Name()] = &compState{Status: Status{Name: c.Name(), State: StateUnknown, Health: HealthUnknown}}
}

// Remove forgets a component. Its container stays: removing it is the
// caller's business.
func (s *Supervisor) Remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.comps {
		if c.Name() == name {
			s.comps = append(s.comps[:i:i], s.comps[i+1:]...)
			break
		}
	}
	delete(s.states, name)
}

func (s *Supervisor) components() []Component {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Component(nil), s.comps...)
}

func isSystem(c Component) bool {
	_, ok := c.(Roled)
	return !ok
}

// Statuses returns Docker and every system component, in the order added.
func (s *Supervisor) Statuses() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Status{s.docker}
	for _, c := range s.comps {
		if isSystem(c) {
			st := s.states[c.Name()].Status
			if d, ok := c.(Detailed); ok {
				st.Details = d.Details()
			}
			out = append(out, st)
		}
	}
	return out
}

// CoreImage returns the sha256 image ID of the running core container, if known.
func (s *Supervisor) CoreImage() string {
	v, _ := s.coreImage.Load().(string)
	return v
}

// Status returns the state of one component.
func (s *Supervisor) Status(name string) (Status, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[name]
	if !ok {
		return Status{}, false
	}
	return st.Status, true
}

// DockerStatus returns the state of the Docker connection.
func (s *Supervisor) DockerStatus() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.docker
}

// Poke asks for a pass soon.
func (s *Supervisor) Poke() { s.poke() }

// Events returns the incident log, newest first.
func (s *Supervisor) Events(ctx context.Context, limit int, before int64) ([]store.ComponentEvent, error) {
	return s.cfg.Journal.ComponentEvents(ctx, limit, before)
}

// Record writes an incident log entry and logs it.
func (s *Supervisor) Record(ctx context.Context, component, kind, message string, exitCode *int) {
	e := store.ComponentEvent{At: s.cfg.Now(), Component: component, Kind: kind, ExitCode: exitCode, Message: message}
	attrs := []any{"component", component, "kind", kind, "message", message}
	if exitCode != nil {
		attrs = append(attrs, "exit_code", *exitCode)
	}
	s.cfg.Logger.Info("component event", attrs...)
	if _, err := s.cfg.Journal.AddComponentEvent(context.WithoutCancel(ctx), e); err != nil {
		s.cfg.Logger.Warn("component event not saved", "err", err)
	}
}

// poke asks the run loop for a pass soon.
func (s *Supervisor) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// labelsOf are the labels of a component's container and volumes.
func (s *Supervisor) labelsOf(c Component) map[string]string {
	r, ok := c.(Roled)
	if !ok {
		return s.Labels("system", c.Name())
	}
	l := s.Labels(r.Role(), c.Name())
	for k, v := range r.ExtraLabels() {
		l[k] = v
	}
	return l
}

// Labels of every object of the installation.
func (s *Supervisor) Labels(role, component string) map[string]string {
	l := map[string]string{dockerproxy.LabelInstall: s.cfg.Install, dockerproxy.LabelRole: role}
	if component != "" {
		l[dockerproxy.LabelComponent] = component
	}
	return l
}

// ContainerName is the container name of a component.
func (s *Supervisor) ContainerName(component string) string { return s.cfg.Install + "-" + component }

// Install returns the installation name.
func (s *Supervisor) Install() string { return s.cfg.Install }

// BackupsVolume returns the shared backups volume name of the installation.
func (s *Supervisor) BackupsVolume() string { return s.cfg.Install + "-backups" }

// EnsureNetwork ensures the installation network exists and the core container is connected to it.
func (s *Supervisor) EnsureNetwork(ctx context.Context) error {
	return s.ensureNetwork(ctx)
}

func (s *Supervisor) isSuspended(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.suspended[name]
}

// Suspend pauses supervision of a component and cleanly stops its container
// without recording an incident, for backup, snapshot, update or rollback.
func (s *Supervisor) Suspend(ctx context.Context, name string) error {
	s.pass.Lock()
	defer s.pass.Unlock()

	now := s.cfg.Now()
	s.mu.Lock()
	s.suspended[name] = true
	if st, ok := s.states[name]; ok {
		st.expectStop = now
	}
	s.mu.Unlock()

	err := s.cfg.Docker.ContainerStop(ctx, s.ContainerName(name), StopTimeout)
	if errors.Is(err, docker.ErrNotFound) {
		return nil
	}
	return err
}

// Resume re-enables supervision of a component and reconciles it immediately.
func (s *Supervisor) Resume(ctx context.Context, name string) error {
	s.mu.Lock()
	delete(s.suspended, name)
	s.mu.Unlock()
	if s.component(name) == nil {
		return nil
	}
	return s.ReconcileComponent(ctx, name)
}

// Run supervises until ctx ends.
func (s *Supervisor) Run(ctx context.Context) {
	go s.watchEvents(ctx)

	reconcile := time.NewTicker(reconcileEvery)
	defer reconcile.Stop()
	checks := time.NewTicker(checkSoonEvery)
	defer checks.Stop()
	prune := time.NewTicker(time.Hour)
	defer prune.Stop()

	s.Reconcile(ctx)
	s.CheckAll(ctx, false)
	for {
		select {
		case <-ctx.Done():
			return
		case <-reconcile.C:
			s.Reconcile(ctx)
		case <-s.wake:
			s.Reconcile(ctx)
		case <-checks.C:
			s.CheckAll(ctx, false)
		case <-prune.C:
			if n, err := s.cfg.Journal.DeleteComponentEventsBefore(ctx, s.cfg.Now().Add(-keepEvents)); err != nil {
				s.cfg.Logger.Warn("prune component events", "err", err)
			} else if n > 0 {
				s.cfg.Logger.Info("pruned component events", "count", n)
			}
		}
	}
}

func (s *Supervisor) watchEvents(ctx context.Context) {
	for ctx.Err() == nil {
		// A pass after every (re)connection catches what the gap hid.
		s.poke()
		err := s.cfg.Docker.Events(ctx, map[string]string{dockerproxy.LabelInstall: s.cfg.Install}, s.HandleEvent)
		if ctx.Err() != nil {
			return
		}
		s.cfg.Logger.Debug("docker events stream ended", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Supervisor) setDocker(ctx context.Context, err error) {
	s.mu.Lock()
	now := s.cfg.Now()
	prev := s.docker.State
	if err != nil {
		if prev != StateUnavailable {
			s.docker.Since = &now
		}
		s.docker.State, s.docker.Health, s.docker.Message = StateUnavailable, HealthUnhealthy, "нет связи с Docker через прокси"
	} else {
		if prev != StateRunning {
			s.docker.Since = &now
		}
		s.docker.State, s.docker.Health, s.docker.Message = StateRunning, HealthHealthy, ""
	}
	s.docker.CheckedAt = &now
	if err != nil {
		for _, st := range s.states {
			st.State, st.Health = StateUnknown, HealthUnknown
		}
	}
	s.mu.Unlock()

	switch {
	case err != nil && prev == StateRunning:
		s.Record(ctx, DockerComponent, KindUnavailable, err.Error(), nil)
	case err == nil && prev == StateUnavailable:
		s.Record(ctx, DockerComponent, KindAvailable, "", nil)
	}
}

// Reconcile brings Docker to the desired state once.
func (s *Supervisor) Reconcile(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	s.pass.Lock()
	defer s.pass.Unlock()
	err := s.cfg.Docker.Ping(ctx)
	s.setDocker(ctx, err)
	if err != nil {
		s.cfg.Logger.Debug("docker unavailable", "err", err)
		return
	}
	if err := s.ensureNetwork(ctx); err != nil {
		s.cfg.Logger.Warn("installation network", "err", err)
	}
	for _, c := range s.components() {
		if err := s.reconcileOne(ctx, c); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn("reconcile component", "component", c.Name(), "err", err)
			s.update(c.Name(), func(st *compState) { st.Message = err.Error() })
		}
	}
}

// ReconcileComponent brings one component to its desired state now and
// returns what went wrong: the installation of a module waits for it.
func (s *Supervisor) ReconcileComponent(ctx context.Context, name string) error {
	s.pass.Lock()
	defer s.pass.Unlock()
	c := s.component(name)
	if c == nil {
		return fmt.Errorf("компонента %s нет", name)
	}
	if err := s.reconcileOne(ctx, c); err != nil {
		s.update(name, func(st *compState) { st.Message = err.Error() })
		return err
	}
	return nil
}

// Restart restarts a running component on purpose, e.g. a module that went
// silent, and records why.
func (s *Supervisor) Restart(ctx context.Context, name, kind, reason string) error {
	now := s.cfg.Now()
	s.update(name, func(st *compState) { st.expectStop, st.expectStart = now, now })
	if err := s.cfg.Docker.ContainerRestart(ctx, s.ContainerName(name), StopTimeout); err != nil {
		return err
	}
	c := s.component(name)
	if c != nil {
		s.markStarted(name, c.Image().String())
	}
	s.Record(ctx, name, kind, reason, nil)
	return nil
}

// StopTimeout is how long a stopped container gets before it is killed: 30 s
// for the module and some slack.
const StopTimeout = 35 * time.Second

// ensureNetwork creates the installation network and connects the core to it.
func (s *Supervisor) ensureNetwork(ctx context.Context) error {
	net, err := s.cfg.Docker.NetworkInspect(ctx, s.cfg.Install)
	if errors.Is(err, docker.ErrNotFound) {
		s.cfg.Logger.Info("creating installation network", "name", s.cfg.Install)
		if err := s.cfg.Docker.NetworkCreate(ctx, network.CreateRequest{
			Name: s.cfg.Install, Driver: "bridge", Internal: true, Labels: s.Labels("system", ""),
		}); err != nil {
			return err
		}
		net, err = s.cfg.Docker.NetworkInspect(ctx, s.cfg.Install)
	}
	if err != nil {
		return err
	}
	cores, err := s.cfg.Docker.ContainerList(ctx, map[string]string{
		dockerproxy.LabelInstall: s.cfg.Install, dockerproxy.LabelRole: "core",
	})
	if err != nil {
		return err
	}
	for _, c := range cores {
		if c.ImageID != "" {
			s.coreImage.Store(c.ImageID)
		}
		if _, ok := net.Containers[c.ID]; ok || c.State != container.StateRunning {
			continue
		}
		s.cfg.Logger.Info("connecting the core to the installation network", "container", c.ID)
		if err := s.cfg.Docker.NetworkConnect(ctx, s.cfg.Install, c.ID); err != nil {
			return err
		}
	}
	return nil
}

// specOf returns the full container wanted, labels and spec hash included.
func (s *Supervisor) specOf(c Component) (container.CreateRequest, string) {
	spec := c.Spec()
	if spec.Config == nil {
		spec.Config = &container.Config{}
	}
	spec.Config.Image = c.Image().Ref()
	labels := s.labelsOf(c)
	for k, v := range spec.Config.Labels {
		labels[k] = v
	}
	spec.Config.Labels = labels
	var extra []string
	if nc, ok := c.(Networked); ok {
		extra = nc.ExtraNetworks()
	}
	b, _ := json.Marshal(struct {
		Spec          container.CreateRequest
		ExtraNetworks []string
	}{spec, extra})
	sum := sha256.Sum256(b)
	hash := hex.EncodeToString(sum[:16])
	labels[dockerproxy.LabelSpec] = hash
	return spec, hash
}

func (s *Supervisor) update(name string, fn func(st *compState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.states[name]; ok {
		fn(st)
	}
}

func (st *compState) set(state string, now time.Time, msg string) {
	if st.State != state {
		st.Since = &now
	}
	st.State, st.Message = state, msg
}

func (s *Supervisor) reconcileOne(ctx context.Context, c Component) error {
	if s.isSuspended(c.Name()) {
		return nil
	}
	if c.Image().Ref() == "" {
		return errors.New("образ компонента ещё не определён")
	}
	name := c.Name()
	cname := s.ContainerName(name)
	spec, hash := s.specOf(c)

	ctr, err := s.cfg.Docker.ContainerInspect(ctx, cname)
	missing := errors.Is(err, docker.ErrNotFound)
	if err != nil && !missing {
		return err
	}
	running := !missing && ctr.State != nil && ctr.State.Running
	if err := c.Prepare(ctx, running); err != nil {
		return err
	}
	if sc, ok := c.(Stoppable); ok && !sc.WantRunning() {
		return s.keepStopped(ctx, name, cname, missing, running)
	}

	switch {
	case missing:
		seen, err := s.cfg.Journal.HasComponentEvents(ctx, name)
		if err != nil {
			return err
		}
		if seen {
			s.Record(ctx, name, KindMissing, "", nil)
		}
		if err := s.create(ctx, c, cname, spec); err != nil {
			return err
		}
		kind := KindCreated
		if seen {
			kind = KindRecreated
		}
		s.Record(ctx, name, kind, "", nil)
		return nil

	case ctr.Config == nil || ctr.Config.Labels[dockerproxy.LabelSpec] != hash:
		s.update(name, func(st *compState) { st.expectStop = s.cfg.Now() })
		if err := s.cfg.Docker.ContainerRemove(ctx, cname, true); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return err
		}
		if err := s.create(ctx, c, cname, spec); err != nil {
			return err
		}
		s.Record(ctx, name, KindRecreated, "изменилась конфигурация", nil)
		return nil
	}

	now := s.cfg.Now()
	switch ctr.State.Status {
	case container.StateRunning:
		started, _ := time.Parse(time.RFC3339Nano, ctr.State.StartedAt)
		img := c.Image().String()
		s.update(name, func(st *compState) {
			st.Image = img
			switch st.State {
			case StateRunning, StateStarting:
			case StateFailing:
				// Up long enough since the last crash: no longer failing.
				if now.Sub(st.runningSince) > crashWindow {
					st.crashes, st.failingShown = nil, false
					st.set(StateRunning, now, "")
				}
			default:
				// Found running, e.g. after a restart of the core: running
				// once the first check passes.
				st.runningSince = started
				st.set(StateStarting, now, "")
			}
		})
		return nil
	case container.StateRestarting:
		s.update(name, func(st *compState) {
			st.set(StateRestarting, now, "Docker перезапускает контейнер")
		})
		return nil
	case container.StatePaused, container.StateRemoving:
		s.update(name, func(st *compState) { st.set(StateStopped, now, "контейнер: "+string(ctr.State.Status)) })
		return nil
	case container.StateDead:
		s.update(name, func(st *compState) { st.expectStop = now })
		return s.cfg.Docker.ContainerRemove(ctx, cname, true) // created again on the next pass
	}

	// created or exited: start it, after the crash pause.
	var wait time.Duration
	s.update(name, func(st *compState) { wait = st.nextStart.Sub(now) })
	if wait > 0 {
		s.update(name, func(st *compState) {
			state := StateRestarting
			if len(st.crashes) >= failingCrashes {
				state = StateFailing
			}
			st.set(state, now, fmt.Sprintf("повторный запуск через %s", wait.Round(time.Second)))
		})
		time.AfterFunc(wait, s.poke)
		return nil
	}
	code := ctr.State.ExitCode
	s.update(name, func(st *compState) { st.expectStart = now })
	if err := s.cfg.Docker.ContainerStart(ctx, cname); err != nil {
		return err
	}
	s.markStarted(name, c.Image().String())
	msg := "был остановлен"
	if ctr.State.Status == container.StateCreated {
		msg = "не был запущен"
	}
	s.Record(ctx, name, KindRestarted, msg, &code)
	return nil
}

// keepStopped stops a component meant to stay stopped.
func (s *Supervisor) keepStopped(ctx context.Context, name, cname string, missing, running bool) error {
	now := s.cfg.Now()
	if running {
		s.update(name, func(st *compState) { st.expectStop = now })
		if err := s.cfg.Docker.ContainerStop(ctx, cname, StopTimeout); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return err
		}
	}
	msg := ""
	if missing {
		msg = "контейнер создастся при запуске"
	}
	s.update(name, func(st *compState) {
		st.set(StateStopped, now, msg)
		st.Health = HealthUnknown
		st.crashes, st.failingShown, st.nextStart = nil, false, time.Time{}
	})
	return nil
}

func (s *Supervisor) markStarted(name, image string) {
	now := s.cfg.Now()
	s.update(name, func(st *compState) {
		st.runningSince = now
		st.Image = image
		state := StateStarting
		if len(st.crashes) >= failingCrashes {
			state = StateFailing
		}
		st.set(state, now, "")
		st.Health = HealthUnknown
	})
}

// EnsureImage pulls an image unless it is present.
func (s *Supervisor) EnsureImage(ctx context.Context, ref string) error {
	ok, err := s.cfg.Docker.ImageExists(ctx, ref)
	if err != nil || ok {
		return err
	}
	s.cfg.Logger.Info("pulling image", "image", ref)
	return s.cfg.Docker.ImagePull(ctx, ref)
}

func (s *Supervisor) create(ctx context.Context, c Component, cname string, spec container.CreateRequest) error {
	name := c.Name()
	now := s.cfg.Now()
	s.update(name, func(st *compState) { st.set(StateStarting, now, "готовлю контейнер") })
	if err := s.EnsureImage(ctx, c.Image().Ref()); err != nil {
		return err
	}
	for _, v := range c.Volumes() {
		if err := s.cfg.Docker.VolumeCreate(ctx, volume.CreateRequest{Name: v, Labels: s.labelsOf(c)}); err != nil {
			return err
		}
	}
	if err := c.BeforeCreate(ctx); err != nil {
		return err
	}
	if _, err := s.cfg.Docker.ContainerCreate(ctx, cname, spec); err != nil {
		return err
	}
	if nc, ok := c.(Networked); ok {
		for _, netName := range nc.ExtraNetworks() {
			if err := s.cfg.Docker.NetworkConnect(ctx, netName, cname); err != nil {
				_ = s.cfg.Docker.ContainerRemove(ctx, cname, true)
				return err
			}
		}
	}
	s.update(name, func(st *compState) { st.expectStart = s.cfg.Now() })
	if err := s.cfg.Docker.ContainerStart(ctx, cname); err != nil {
		return err
	}
	s.markStarted(name, c.Image().String())
	return nil
}

func (s *Supervisor) component(name string) Component {
	for _, c := range s.components() {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

// HandleEvent records a Docker event of an installation container.
func (s *Supervisor) HandleEvent(m events.Message) {
	name := m.Actor.Attributes[dockerproxy.LabelComponent]
	if s.component(name) == nil || s.isSuspended(name) {
		return
	}
	ctx := context.Background()
	now := s.cfg.Now()
	switch m.Action {
	case events.ActionDie:
		var code *int
		if v, ok := m.Actor.Attributes["exitCode"]; ok {
			var c int
			if _, err := fmt.Sscan(v, &c); err == nil {
				code = &c
			}
		}
		ours, failingNow := false, false
		var pause time.Duration
		s.update(name, func(st *compState) {
			if !st.expectStop.IsZero() && now.Sub(st.expectStop) < expectWindow {
				st.expectStop = time.Time{}
				ours = true
				return
			}
			kept := st.crashes[:0]
			for _, t := range st.crashes {
				if now.Sub(t) < crashWindow {
					kept = append(kept, t)
				}
			}
			st.crashes = append(kept, now)
			pause = backoffFirst << (len(st.crashes) - 1)
			if pause > backoffMax || pause <= 0 {
				pause = backoffMax
			}
			st.nextStart = now.Add(pause)
			state := StateRestarting
			if len(st.crashes) >= failingCrashes {
				state = StateFailing
				if !st.failingShown {
					st.failingShown, failingNow = true, true
				}
			} else {
				st.failingShown = false
			}
			st.set(state, now, "контейнер остановился")
			st.Health = HealthUnknown
		})
		if ours {
			return
		}
		s.Record(ctx, name, KindExited, "", code)
		if failingNow {
			s.Record(ctx, name, KindFailing,
				fmt.Sprintf("%d падений за %s — паузы между запусками растут до %s", failingCrashes, crashWindow, backoffMax), nil)
		}
		s.poke()
	case events.ActionOOM:
		s.Record(ctx, name, KindOOM, "", nil)
	case events.ActionStart:
		ours := false
		s.update(name, func(st *compState) {
			if !st.expectStart.IsZero() && now.Sub(st.expectStart) < expectWindow {
				st.expectStart = time.Time{}
				ours = true
			}
		})
		if !ours {
			s.markStarted(name, s.component(name).Image().String())
			s.Record(ctx, name, KindStarted, "", nil)
		}
	case events.ActionDestroy:
		ours := false
		s.update(name, func(st *compState) {
			ours = !st.expectStop.IsZero() && now.Sub(st.expectStop) < expectWindow
		})
		if !ours {
			s.poke()
		}
	}
}

// CheckAll runs the checks that are due; force runs every check.
func (s *Supervisor) CheckAll(ctx context.Context, force bool) {
	for _, c := range s.components() {
		name := c.Name()
		if s.isSuspended(name) {
			continue
		}
		now := s.cfg.Now()
		grace := graceAfterRun
		if g, ok := c.(Graced); ok {
			grace = g.Grace()
		}
		due, running := false, false
		var since time.Time
		s.mu.Lock()
		st, ok := s.states[name]
		if !ok {
			s.mu.Unlock()
			continue
		}
		running = st.State == StateRunning || st.State == StateStarting || st.State == StateFailing
		since = st.runningSince
		every := checkEvery
		if st.Health != HealthHealthy {
			every = checkSoonEvery
		}
		due = force || st.CheckedAt == nil || now.Sub(*st.CheckedAt) >= every-time.Second
		s.mu.Unlock()
		if !running || !due {
			continue
		}

		cctx, cancel := context.WithTimeout(ctx, checkTimeout)
		err := c.Check(cctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		now = s.cfg.Now()
		var record, msg string
		s.update(name, func(st *compState) {
			st.CheckedAt = &now
			if err == nil {
				if st.Health == HealthUnhealthy {
					record = KindHealthy
				}
				st.Health = HealthHealthy
				if st.State == StateStarting {
					st.set(StateRunning, now, "")
				}
				if st.State == StateRunning {
					st.Message = ""
				}
				return
			}
			if now.Sub(since) < grace && st.Health != HealthHealthy {
				st.Message = "запускается: " + err.Error()
				return
			}
			if st.Health != HealthUnhealthy {
				record, msg = KindUnhealthy, err.Error()
			}
			st.Health = HealthUnhealthy
			st.Message = err.Error()
		})
		if record != "" {
			s.Record(ctx, name, record, msg, nil)
		}
	}
}
