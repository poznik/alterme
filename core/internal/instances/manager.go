// Package instances manages the lifecycle of installed module instances:
// catalog verification, bus accounts/streams/buckets, database provisioning,
// sandboxed containers, runtime files, health heartbeats and hot config reload.
package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"
	"github.com/nats-io/nats.go"

	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/dockerproxy"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

const (
	firstPulseGrace = 120 * time.Second
	pulseTimeout    = 90 * time.Second
	configTimeout   = 10 * time.Second
	restoreTimeout  = 10 * time.Second
	installTimeout  = 10 * time.Minute
	silentCheckTick = 5 * time.Second
	silentWindow    = 15 * time.Minute
	silentMaxCount  = 5
	silentBackoff0  = time.Second
	silentBackoffN  = 5 * time.Minute
	defaultLogsTail = 200
	maxLogsTail     = 2000
)

// Domain errors mapped by the HTTP API to status codes.
var (
	ErrModuleNotFound        = errors.New("модуль не найден в каталоге")
	ErrInstanceNotFound      = errors.New("экземпляр не найден")
	ErrInvalidName           = errors.New("некорректное имя экземпляра")
	ErrNameTaken             = errors.New("экземпляр с таким именем уже есть")
	ErrSingleInstance        = errors.New("можно установить только один экземпляр этого модуля")
	ErrRightsMismatch        = errors.New("список прав устарел — обновите страницу и проверьте права заново")
	ErrMissingSecret         = errors.New("не задан обязательный секрет")
	ErrInvalidSecret         = errors.New("неизвестный или пустой секрет")
	ErrBadConfirm            = errors.New("подтверждение не совпадает с именем экземпляра")
	ErrInstalling            = errors.New("экземпляр сейчас устанавливается или удаляется")
	ErrInvalidServiceSpheres = errors.New("некорректные служебные сферы")
	ErrBusy                  = errors.New("сейчас выполняется другая операция обслуживания")
	ErrRightsChanged         = errors.New("изменились права или мажорная версия — требуется новое согласие")
	ErrInvalidVersion        = errors.New("выберите версию выше текущей")
	ErrBackupNotFound        = errors.New("точка отката не найдена")
)

// Docker is what the instance manager needs of the Docker Engine API.
type Docker interface {
	system.Docker
	ImageUser(ctx context.Context, ref string) (string, error)
	ContainerFile(ctx context.Context, name, path string) ([]byte, error)
	ContainerLogs(ctx context.Context, name string, tail int) ([]byte, error)
	VolumeRemove(ctx context.Context, name string) error
}

// Store is what the instance manager needs of SQLite.
type Store interface {
	Instances(ctx context.Context) ([]store.Instance, error)
	Instance(ctx context.Context, name string) (store.Instance, error)
	AddInstance(ctx context.Context, in store.Instance, secrets map[string][]byte) error
	SetInstancePhase(ctx context.Context, name, phase string) error
	SetInstanceDesired(ctx context.Context, name, desired string) error
	SetInstanceConfig(ctx context.Context, name string, config []byte) error
	SetInstanceDBPassword(ctx context.Context, name string, pw []byte) error
	EnsureInstanceProxyKey(ctx context.Context, name string, key []byte) ([]byte, error)
	DeleteInstance(ctx context.Context, name, natsUser string) error
	InstanceSecrets(ctx context.Context, name string) (map[string][]byte, error)
	PutInstanceSecrets(ctx context.Context, name string, secrets map[string][]byte, now time.Time) error
	NATSUsers(ctx context.Context) ([]store.NATSUser, error)
	PutNATSUser(ctx context.Context, u store.NATSUser) error
	DeleteNATSUser(ctx context.Context, name string) error
	SetInstanceOp(ctx context.Context, name, op string) error
	ClearAllInstanceOps(ctx context.Context) (int64, error)
	AcknowledgeRestored(ctx context.Context, name, restoreID string) (bool, error)
	ApplyInstanceState(ctx context.Context, in store.Instance, secrets map[string][]byte, now time.Time, requeueRestored bool) error
	AddInstanceBackup(ctx context.Context, b store.InstanceBackup) error
	InstanceBackups(ctx context.Context, instance string) ([]store.InstanceBackup, error)
	InstanceBackup(ctx context.Context, instance, id string) (store.InstanceBackup, error)
	DeleteInstanceBackup(ctx context.Context, id string) error
}

// Bus is the NATS system component interface.
type Bus interface {
	Apply(ctx context.Context) error
	Core() (*nats.Conn, error)
	URL() string
	SetPermissions(fn func() map[string]manifest.Permissions)
}

// Postgres is the Postgres system component interface.
type Postgres interface {
	Host() string
	Connect(ctx context.Context, database string) (*pgx.Conn, error)
}

// Catalog provides module manifests by id and version.
type Catalog interface {
	Find(id, version string) (*manifest.Manifest, bool)
	Versions(id string) []*manifest.Manifest
}

// Config configures a Manager.
type Config struct {
	Install      string
	InstancesDir string
	BackupsDir   string
	OpLock       *sync.Mutex
	Docker       Docker
	Store        Store
	Supervisor   *system.Supervisor
	Bus          Bus
	Postgres     Postgres
	Catalog      Catalog
	Logger       *slog.Logger
	Now          func() time.Time
}

// InstallRequest is the payload of POST /api/instances.
type InstallRequest struct {
	Module         string            `json:"module"`
	Version        string            `json:"version"`
	Name           string            `json:"name"`
	Config         map[string]any    `json:"config"`
	Secrets        map[string]string `json:"secrets"`
	RightsSHA256   string            `json:"rights_sha256"`
	ServiceSpheres []string          `json:"service_spheres,omitempty"`
}

// Check is one named health check reported by a module heartbeat.
type Check struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// Summary is an entry in GET /api/instances.
type Summary struct {
	Name            string     `json:"name"`
	Module          string     `json:"module"`
	Version         string     `json:"version"`
	Phase           string     `json:"phase"`
	Desired         string     `json:"desired"`
	State           string     `json:"state"`
	Status          string     `json:"status"`
	Message         string     `json:"message,omitempty"`
	Since           *time.Time `json:"since,omitempty"`
	PendingRestored bool       `json:"pending_restored,omitempty"`
}

// SecretState describes one manifest secret without leaking its value.
type SecretState struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Setup string `json:"setup,omitempty"`
	Set   bool   `json:"set"`
}

// Detail is the full state of one instance in GET /api/instances/{name}.
type Detail struct {
	Summary
	AIRegistry     *AIRegistry       `json:"ai_registry,omitempty"`
	DataAccess     string            `json:"data_access"`
	ServiceSpheres []string          `json:"service_spheres,omitempty"`
	Places         []PlaceUsage      `json:"places,omitempty"`
	Checks         []Check           `json:"checks"`
	Config         map[string]any    `json:"config"`
	ConfigSchema   any               `json:"config_schema,omitempty"`
	Secrets        []SecretState     `json:"secrets"`
	Rights         []manifest.Line   `json:"rights"`
	UIPages        []manifest.UIPage `json:"ui_pages,omitempty"`
}

type pulseState struct {
	at          time.Time
	status      string
	checks      []Check
	message     string
	silents     []time.Time
	nextRestart time.Time
	failing     bool
}

// Manager orchestrates module instances.
type Manager struct {
	install      string
	instancesDir string
	backupsDir   string
	opLock       *sync.Mutex
	docker       Docker
	store        Store
	sup          *system.Supervisor
	bus          Bus
	pg           Postgres
	cat          Catalog
	logger       *slog.Logger
	now          func() time.Time

	bgMu      sync.Mutex
	bgCtx     context.Context
	pulls     map[string]bool // image references being fetched after a restart
	restoring map[string]bool // instance -> sys.<name>.restored in flight
	wg        sync.WaitGroup

	opMu  sync.Mutex
	locks map[string]*sync.Mutex

	quotaMu    sync.Mutex
	pendingBus map[string]*manifest.Manifest
	busUsage   func(context.Context) (busUsage, error)

	pulseMu      sync.Mutex
	pulses       map[string]*pulseState
	started      map[string]time.Time
	users        map[string]string // instance -> parsed "uid:gid"
	busSync      map[string]bool   // instance -> bus objects ensured
	gateDirty    bool
	gateLastSync string

	ensureBus       func(context.Context, string, *manifest.Manifest) error
	cleanupBus      func(context.Context, string, *manifest.Manifest) error
	requestRestored func(context.Context, string, []byte) (*nats.Msg, error)
}

// NewManager creates an instance Manager and wires its bus permissions source.
func NewManager(cfg Config) *Manager {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.OpLock == nil {
		cfg.OpLock = &sync.Mutex{}
	}
	m := &Manager{
		install:      cfg.Install,
		instancesDir: cfg.InstancesDir,
		backupsDir:   cfg.BackupsDir,
		opLock:       cfg.OpLock,
		docker:       cfg.Docker,
		store:        cfg.Store,
		sup:          cfg.Supervisor,
		bus:          cfg.Bus,
		pg:           cfg.Postgres,
		cat:          cfg.Catalog,
		logger:       cfg.Logger,
		now:          cfg.Now,
		bgCtx:        context.Background(),
		pulls:        map[string]bool{},
		locks:        map[string]*sync.Mutex{},
		pulses:       map[string]*pulseState{},
		started:      map[string]time.Time{},
		users:        map[string]string{},
		busSync:      map[string]bool{},
		restoring:    map[string]bool{},
		pendingBus:   map[string]*manifest.Manifest{},
	}
	m.busUsage = m.readBusUsage
	if cfg.Bus != nil {
		cfg.Bus.SetPermissions(m.Permissions)
	}
	m.ensureBus = func(ctx context.Context, name string, man *manifest.Manifest) error {
		if m.bus == nil {
			return nil
		}
		nc, err := m.bus.Core()
		if err != nil {
			return err
		}
		return ensureInstanceBus(ctx, nc, name, man)
	}
	m.cleanupBus = func(ctx context.Context, name string, man *manifest.Manifest) error {
		if m.bus == nil {
			return nil
		}
		if nc, err := m.bus.Core(); err == nil && nc.IsConnected() {
			return cleanupInstanceBus(ctx, nc, name, man)
		}
		return nil
	}
	m.requestRestored = func(ctx context.Context, subject string, data []byte) (*nats.Msg, error) {
		nc, err := m.bus.Core()
		if err != nil {
			return nil, err
		}
		if !nc.IsConnected() {
			return nil, nats.ErrDisconnected
		}
		return nc.RequestWithContext(ctx, subject, data)
	}
	return m
}

func (m *Manager) lockFor(name string) *sync.Mutex {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	l, ok := m.locks[name]
	if !ok {
		l = &sync.Mutex{}
		m.locks[name] = l
	}
	return l
}

// Permissions computes exact NATS permissions for every active module instance.
func (m *Manager) Permissions() map[string]manifest.Permissions {
	rows, err := m.store.Instances(context.Background())
	if err != nil {
		m.logger.Warn("load instances for permissions", "err", err)
		return nil
	}
	var all []manifest.Instance
	for _, r := range rows {
		if r.Phase == store.PhaseRemoving {
			continue
		}
		man, err := manifest.Parse(r.Manifest)
		if err != nil {
			continue
		}
		all = append(all, manifest.Instance{Name: r.Name, Manifest: man})
	}
	out := make(map[string]manifest.Permissions, len(all)+1)
	out[natsconf.UserGate] = manifest.GatePermissions(all)
	for _, self := range all {
		out[natsconf.ModuleUser(self.Name)] = manifest.Rights(self, all)
	}
	return out
}

// DefaultName picks a free valid instance name starting from moduleID.
func (m *Manager) DefaultName(ctx context.Context, moduleID string) (string, error) {
	rows, err := m.store.Instances(ctx)
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, r := range rows {
		taken[r.Name] = true
	}
	if !taken[moduleID] && manifest.ValidInstanceName(moduleID) == nil {
		return moduleID, nil
	}
	for n := 2; n < 1000; n++ {
		cand := fmt.Sprintf("%s-%d", moduleID, n)
		if len(cand) > manifest.MaxInstanceName {
			trim := manifest.MaxInstanceName - len(fmt.Sprintf("-%d", n))
			if trim < 1 {
				break
			}
			cand = fmt.Sprintf("%s-%d", strings.TrimRight(moduleID[:trim], "-"), n)
		}
		if !taken[cand] && manifest.ValidInstanceName(cand) == nil {
			return cand, nil
		}
	}
	return "", ErrInvalidName
}

// Run recovers interrupted operations, restores ready instances and monitors
// heartbeats until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	m.bgMu.Lock()
	m.bgCtx = ctx
	if m.restoring == nil {
		m.restoring = map[string]bool{}
	}
	m.bgMu.Unlock()

	m.recover(ctx)

	var sub, gateSub, toolsSub *nats.Subscription
	defer func() {
		if sub != nil {
			_ = sub.Unsubscribe()
		}
		if gateSub != nil {
			_ = gateSub.Unsubscribe()
		}
		if toolsSub != nil {
			_ = toolsSub.Unsubscribe()
		}
		// A health callback may still be scheduling its last restore request.
		m.bgMu.Lock()
		m.restoring = nil
		m.bgMu.Unlock()
		m.wg.Wait()
	}()

	m.markGateDirty()
	ticker := time.NewTicker(silentCheckTick)
	defer ticker.Stop()

	for {
		sub = m.ensureHealthSub(sub)
		gateSub = m.ensureCoreSub(gateSub, "rpc.core.v1.instances.list", m.handleCoreInstancesList)
		toolsSub = m.ensureCoreSub(toolsSub, toolsSubject, m.handleToolsList)
		m.syncReady(ctx)
		m.flushGateSync(ctx)
		m.checkSilent(ctx)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Wait blocks until all background tasks finish (used in tests).
func (m *Manager) Wait() { m.wg.Wait() }

func (m *Manager) recover(ctx context.Context) {
	if n, err := m.store.ClearAllInstanceOps(ctx); err != nil {
		m.logger.Warn("clear interrupted instance ops", "err", err)
	} else if n > 0 {
		m.logger.Info("cleared interrupted instance ops", "count", n)
	}
	rows, err := m.store.Instances(ctx)
	if err != nil {
		m.logger.Warn("recover instances", "err", err)
		return
	}
	for _, r := range rows {
		man, perr := manifest.Parse(r.Manifest)
		switch r.Phase {
		case store.PhaseInstalling, store.PhaseRemoving:
			m.logger.Info("cleaning up interrupted instance", "instance", r.Name, "phase", r.Phase)
			_ = m.purge(ctx, r.Name, man)
		case store.PhaseReady:
			if perr != nil {
				m.logger.Warn("corrupt stored manifest", "instance", r.Name, "err", perr)
				continue
			}
			if err := m.restoreFiles(ctx, r, man); err != nil {
				m.logger.Warn("restore runtime files", "instance", r.Name, "err", err)
			}
		}
	}
}

func (m *Manager) syncReady(ctx context.Context) {
	rows, err := m.store.Instances(ctx)
	if err != nil {
		return
	}
	users, err := m.store.NATSUsers(ctx)
	if err != nil {
		return
	}
	for _, r := range rows {
		if r.Phase != store.PhaseReady {
			continue
		}
		if !m.syncComponent(ctx, r.Name, users) {
			continue
		}
		if r.PendingRestored {
			m.pulseMu.Lock()
			ps := m.pulses[r.Name]
			hasPulse := ps != nil && !ps.at.Before(m.started[r.Name])
			m.pulseMu.Unlock()
			if hasPulse {
				m.maybeSendRestored(r.Name)
			}
		}
	}
}

func (m *Manager) syncComponent(ctx context.Context, name string, users []store.NATSUser) bool {
	if _, registered := m.sup.Status(componentName(name)); registered && m.busReady(name) {
		return true
	}
	// Removal or an update may have won the race since the list was read.
	// Do not recreate a removed inbox or provision an outdated manifest.
	lock := m.lockFor(name)
	if !lock.TryLock() {
		return false
	}
	defer lock.Unlock()
	row, err := m.store.Instance(ctx, name)
	if err != nil || row.Phase != store.PhaseReady || row.Op != "" {
		return false
	}
	man, err := manifest.Parse(row.Manifest)
	if err != nil || !m.ensureBusSynced(ctx, name, man, users) {
		return false
	}
	m.ensureComponentRegistered(ctx, row, man)
	return true
}

func (m *Manager) busReady(name string) bool {
	m.pulseMu.Lock()
	defer m.pulseMu.Unlock()
	return m.bus == nil || m.busSync[name]
}

func (m *Manager) ensureBusSynced(ctx context.Context, name string, man *manifest.Manifest, users []store.NATSUser) bool {
	if m.busReady(name) {
		return true
	}
	if _, ok := natsconf.User(users, natsconf.ModuleUser(name)); !ok {
		return false
	}
	if err := m.ensureBus(ctx, name, man); err != nil {
		m.logger.Debug("sync instance bus deferred", "instance", name, "err", err)
		return false
	}
	if err := m.bus.Apply(ctx); err != nil {
		m.logger.Debug("apply bus permissions deferred", "instance", name, "err", err)
		return false
	}
	m.pulseMu.Lock()
	m.busSync[name] = true
	m.pulseMu.Unlock()
	return true
}

// The supervisor cannot create a module until we know the image user. Fetch
// missing images off the health loop, then let the next tick read fresh state.
func (m *Manager) pullMissingImage(ref string) {
	m.bgMu.Lock()
	defer m.bgMu.Unlock()
	if m.pulls[ref] {
		return
	}
	m.pulls[ref] = true
	bg := m.bgCtx
	m.wg.Go(func() {
		defer func() {
			m.bgMu.Lock()
			delete(m.pulls, ref)
			m.bgMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(bg, installTimeout)
		defer cancel()
		if err := m.sup.EnsureImage(ctx, ref); err != nil {
			m.logger.Warn("fetch missing module image", "image", ref, "err", err)
		}
	})
}

func (m *Manager) ensureComponentRegistered(ctx context.Context, r store.Instance, man *manifest.Manifest) {
	compName := componentName(r.Name)
	if _, ok := m.sup.Status(compName); ok {
		return
	}
	m.pulseMu.Lock()
	uid := m.users[r.Name]
	m.pulseMu.Unlock()
	if uid == "" && m.docker != nil {
		raw, err := m.docker.ImageUser(ctx, man.Image)
		if errors.Is(err, docker.ErrNotFound) {
			m.pullMissingImage(man.Image)
			return
		}
		if err != nil {
			m.logger.Warn("inspect module image", "instance", r.Name, "err", err)
			return
		}
		uid, err = ParseUser(raw)
		if err != nil {
			m.logger.Warn("invalid module image user", "instance", r.Name, "err", err)
			return
		}
		m.pulseMu.Lock()
		m.users[r.Name] = uid
		m.pulseMu.Unlock()
	}
	if uid == "" {
		return
	}
	comp, err := m.buildComponent(r.Name, man, uid, r.Desired == store.DesiredRunning)
	if err != nil {
		m.logger.Warn("build module component", "instance", r.Name, "err", err)
		return
	}
	m.sup.Add(comp)
	m.sup.Poke()
}

func (m *Manager) restoreFiles(ctx context.Context, r store.Instance, man *manifest.Manifest) error {
	users, err := m.store.NATSUsers(ctx)
	if err != nil {
		return err
	}
	u, ok := natsconf.User(users, natsconf.ModuleUser(r.Name))
	if !ok {
		return nil
	}
	secrets, err := m.store.InstanceSecrets(ctx, r.Name)
	if err != nil {
		return err
	}
	dbName := ""
	if man.Storage.Database {
		dbName = DBName(r.Name)
	}
	natsURL := ""
	if m.bus != nil {
		natsURL = m.bus.URL()
	}
	if man.UI != nil && len(r.ProxyKey) == 0 {
		key, err := m.store.EnsureInstanceProxyKey(ctx, r.Name, newProxyKey())
		if err != nil {
			return err
		}
		r.ProxyKey = key
	}
	return WriteFiles(m.instancesDir, r.Name, natsURL, u.Seed, r.Config, secrets, m.pgHost(), dbName, r.DBPassword, r.ProxyKey)
}

func (m *Manager) ensureHealthSub(sub *nats.Subscription) *nats.Subscription {
	if m.bus == nil {
		return nil
	}
	if sub != nil && sub.IsValid() {
		return sub
	}
	nc, err := m.bus.Core()
	if err != nil || !nc.IsConnected() {
		return nil
	}
	newSub, err := nc.Subscribe("sys.*.health", m.handleHealthMsg)
	if err != nil {
		m.logger.Debug("subscribe sys.*.health failed", "err", err)
		return nil
	}
	return newSub
}

type pulsePayload struct {
	Status  string  `json:"status"`
	Checks  []Check `json:"checks"`
	Message string  `json:"message"`
}

func (m *Manager) handleHealthMsg(msg *nats.Msg) {
	parts := strings.Split(msg.Subject, ".")
	if len(parts) != 3 || parts[0] != "sys" || parts[2] != "health" {
		return
	}
	name := parts[1]
	var body pulsePayload
	if err := json.Unmarshal(msg.Data, &body); err != nil {
		return
	}
	switch body.Status {
	case "ok", "degraded", "failing":
	default:
		return
	}
	now := m.now().UTC()
	m.pulseMu.Lock()
	st, ok := m.pulses[name]
	if !ok {
		st = &pulseState{}
		m.pulses[name] = st
	}
	st.at = now
	st.status = body.Status
	st.checks = body.Checks
	st.message = body.Message
	st.silents = nil
	st.nextRestart = time.Time{}
	st.failing = false
	m.pulseMu.Unlock()
	m.maybeSendRestored(name)
}

func (m *Manager) maybeSendRestored(name string) {
	if m.bus == nil {
		return
	}
	// Reserve before reading SQLite so a racing tick can't resend an acknowledged key.
	m.bgMu.Lock()
	defer m.bgMu.Unlock()
	if m.restoring == nil || m.restoring[name] {
		return
	}
	bg := m.bgCtx
	m.restoring[name] = true
	m.wg.Go(func() {
		defer func() {
			m.bgMu.Lock()
			delete(m.restoring, name)
			m.bgMu.Unlock()
		}()
		r, err := m.store.Instance(bg, name)
		if err != nil || !r.PendingRestored || r.RestoreID == "" || r.Phase != store.PhaseReady {
			return
		}
		data, _ := json.Marshal(map[string]string{"restore_id": r.RestoreID})
		rctx, cancel := context.WithTimeout(bg, restoreTimeout)
		defer cancel()
		reply, err := m.requestRestored(rctx, "sys."+name+".restored", data)
		if err != nil {
			m.logger.Debug("restored signal deferred", "instance", name, "err", err)
			return
		}
		status := reply.Header.Get("alter-status")
		if status != "ok" {
			m.logger.Debug("restored signal unacknowledged", "instance", name, "status", status)
			return
		}
		accepted, err := m.store.AcknowledgeRestored(bg, name, r.RestoreID)
		if err != nil {
			m.logger.Warn("clear pending_restored", "instance", name, "err", err)
			return
		}
		if accepted {
			m.sup.Record(bg, componentName(name), system.KindRestored, "модуль принял сигнал о восстановлении", nil)
		}
	})
}

func (m *Manager) checkSilent(ctx context.Context) {
	rows, err := m.store.Instances(ctx)
	if err != nil {
		return
	}
	now := m.now().UTC()
	for _, r := range rows {
		if r.Phase != store.PhaseReady || r.Desired != store.DesiredRunning {
			continue
		}
		supSt, ok := m.sup.Status(componentName(r.Name))
		if !ok || (supSt.State != system.StateRunning && supSt.State != system.StateStarting) {
			continue
		}
		m.pulseMu.Lock()
		ps := m.pulses[r.Name]
		startedAt := m.started[r.Name]
		if startedAt.IsZero() && supSt.Since != nil {
			startedAt = *supSt.Since
		}
		var timedOut bool
		var nextRestart time.Time
		if ps == nil || ps.at.Before(startedAt) {
			timedOut = !startedAt.IsZero() && now.Sub(startedAt) > firstPulseGrace
		} else {
			timedOut = now.Sub(ps.at) > pulseTimeout
		}
		if ps != nil {
			nextRestart = ps.nextRestart
		}
		m.pulseMu.Unlock()

		if !timedOut || (!nextRestart.IsZero() && now.Before(nextRestart)) {
			continue
		}
		m.pulseMu.Lock()
		ps = m.pulses[r.Name]
		if ps == nil {
			ps = &pulseState{}
			m.pulses[r.Name] = ps
		}
		kept := ps.silents[:0]
		for _, t := range ps.silents {
			if now.Sub(t) < silentWindow {
				kept = append(kept, t)
			}
		}
		ps.silents = append(kept, now)
		pause := silentBackoff0 << (len(ps.silents) - 1)
		if pause > silentBackoffN || pause <= 0 {
			pause = silentBackoffN
		}
		if len(ps.silents) >= silentMaxCount {
			ps.failing = true
			pause = silentBackoffN
		}
		ps.nextRestart = now.Add(pause)
		m.pulseMu.Unlock()

		if err := m.sup.Restart(ctx, componentName(r.Name), system.KindSilent, "нет пульса"); err != nil {
			m.logger.Warn("restart silent module", "instance", r.Name, "err", err)
			continue
		}
		m.pulseMu.Lock()
		m.started[r.Name] = now
		m.pulseMu.Unlock()
	}
}

// Install validates everything synchronously, persists the instance in
// installing phase and runs provisioning in the background.
func (m *Manager) Install(ctx context.Context, req InstallRequest) (Summary, error) {
	if m.cat == nil {
		return Summary{}, ErrModuleNotFound
	}
	mod, ok := m.cat.Find(req.Module, req.Version)
	if !ok {
		return Summary{}, ErrModuleNotFound
	}
	if err := manifest.ValidInstanceName(req.Name); err != nil {
		return Summary{}, fmt.Errorf("%w: %v", ErrInvalidName, err)
	}

	lock := m.lockFor(req.Name)
	lock.Lock()
	defer lock.Unlock()

	rows, err := m.store.Instances(ctx)
	if err != nil {
		return Summary{}, err
	}
	for _, r := range rows {
		if r.Name == req.Name {
			return Summary{}, ErrNameTaken
		}
		if mod.Instances == "one" && r.Module == mod.ID {
			return Summary{}, ErrSingleInstance
		}
	}

	cleanCfg, err := validateModuleConfig(mod, req.Config)
	if err != nil {
		return Summary{}, err
	}
	secBytes, err := validateInstallSecrets(mod.Secrets, req.Secrets)
	if err != nil {
		return Summary{}, err
	}
	wantRights := manifest.RightsHash(manifest.Consent(mod))
	if req.RightsSHA256 != wantRights {
		return Summary{}, ErrRightsMismatch
	}
	if len(req.ServiceSpheres) > 0 && mod.Data.Access != "service" {
		return Summary{}, fmt.Errorf("%w: у модуля нет служебного доступа", ErrInvalidServiceSpheres)
	}

	manBytes, err := json.Marshal(mod.Raw)
	if err != nil {
		return Summary{}, err
	}
	cfgBytes, err := json.Marshal(cleanCfg)
	if err != nil {
		return Summary{}, err
	}
	var dbPass []byte
	if mod.Storage.Database {
		dbPass, err = generateDBPassword()
		if err != nil {
			return Summary{}, err
		}
	}

	now := m.now().UTC()
	in := store.Instance{
		Name:         req.Name,
		Module:       mod.ID,
		Version:      mod.Version,
		Manifest:     manBytes,
		Phase:        store.PhaseInstalling,
		Desired:      store.DesiredRunning,
		Config:       cfgBytes,
		RightsSHA256: wantRights,
		ConsentedAt:  now,
		DBPassword:   dbPass,
		CreatedAt:    now,
	}
	if mod.UI != nil {
		in.ProxyKey = newProxyKey()
	}
	release, err := m.reserveBus(ctx, req.Name, mod)
	if err != nil {
		return Summary{}, err
	}
	if err := m.store.AddInstance(ctx, in, secBytes); err != nil {
		release()
		if errors.Is(err, store.ErrExists) {
			return Summary{}, ErrNameTaken
		}
		return Summary{}, err
	}

	serviceSpheres := append([]string(nil), req.ServiceSpheres...)
	m.bgMu.Lock()
	bg := m.bgCtx
	m.bgMu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer release()
		ictx, cancel := context.WithTimeout(bg, installTimeout)
		defer cancel()
		m.installAsync(ictx, in, mod, secBytes, serviceSpheres)
	}()

	return Summary{
		Name:    in.Name,
		Module:  in.Module,
		Version: in.Version,
		Phase:   in.Phase,
		Desired: in.Desired,
		State:   system.StateStarting,
		Status:  "starting",
		Since:   &now,
	}, nil
}

func validateInstallSecrets(defs []manifest.Secret, input map[string]string) (map[string][]byte, error) {
	allowed := map[string]manifest.Secret{}
	for _, s := range defs {
		allowed[s.Key] = s
	}
	for k, v := range input {
		if _, ok := allowed[k]; !ok {
			return nil, fmt.Errorf("%w: неизвестный секрет %q", ErrInvalidSecret, k)
		}
		if v == "" {
			return nil, fmt.Errorf("%w: секрет %q не может быть пустым", ErrInvalidSecret, k)
		}
	}
	out := map[string][]byte{}
	for _, s := range defs {
		val := input[s.Key]
		if val == "" {
			if s.Setup != "login" {
				return nil, fmt.Errorf("%w: %s", ErrMissingSecret, s.Key)
			}
			continue
		}
		out[s.Key] = []byte(val)
	}
	return out, nil
}

func (m *Manager) installAsync(ctx context.Context, in store.Instance, mod *manifest.Manifest, secBytes map[string][]byte, serviceSpheres []string) {
	name := in.Name
	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	fail := func(step string, err error) {
		m.logger.Warn("module install failed", "instance", name, "step", step, "err", err)
		m.sup.Record(context.WithoutCancel(ctx), componentName(name), system.KindInstallFailed, step+": "+err.Error(), nil)
		_ = m.purge(context.WithoutCancel(ctx), name, mod)
	}

	if err := m.sup.EnsureImage(ctx, mod.Image); err != nil {
		fail("образ", err)
		return
	}
	rawUser, err := m.docker.ImageUser(ctx, mod.Image)
	if err != nil {
		fail("пользователь образа", err)
		return
	}
	user, err := ParseUser(rawUser)
	if err != nil {
		fail("пользователь образа", err)
		return
	}

	if err := m.verifyImageManifest(ctx, name, mod); err != nil {
		fail("манифест", err)
		return
	}

	u, err := natsconf.NewUser(natsconf.ModuleUser(name), natsconf.AccountApp, m.now().UTC())
	if err != nil {
		fail("учётка шины", err)
		return
	}
	if err := m.store.PutNATSUser(ctx, u); err != nil {
		fail("учётка шины", err)
		return
	}
	if err := m.bus.Apply(ctx); err != nil {
		fail("права шины", err)
		return
	}
	if err := m.provisionBus(ctx, name, mod); err != nil {
		fail("потоки и бакет", err)
		return
	}

	dbName := ""
	if mod.Storage.Database {
		dbName = DBName(name)
		if err := ensureDatabase(ctx, m.pg, name, string(in.DBPassword)); err != nil {
			fail("база данных", err)
			return
		}
	}

	if mod.Storage.Volume {
		vol := m.volumeName(name)
		if err := m.docker.VolumeCreate(ctx, volume.CreateRequest{Name: vol, Labels: m.volumeLabels(name)}); err != nil {
			fail("том", err)
			return
		}
		if err := m.sup.Chown(ctx, vol, user); err != nil {
			fail("права тома", err)
			return
		}
	}

	if err := WriteFiles(m.instancesDir, name, m.bus.URL(), u.Seed, in.Config, secBytes, m.pgHost(), dbName, in.DBPassword, in.ProxyKey); err != nil {
		fail("файлы", err)
		return
	}

	if len(mod.Network.Internet) > 0 {
		if err := m.ensureInternetNetwork(ctx); err != nil {
			fail("сеть интернета", err)
			return
		}
	}

	comp, err := m.buildComponent(name, mod, user, true)
	if err != nil {
		fail("параметры контейнера", err)
		return
	}
	now := m.now().UTC()
	m.pulseMu.Lock()
	m.users[name] = user
	m.busSync[name] = true
	m.started[name] = now
	m.pulseMu.Unlock()

	m.sup.Add(comp)
	if err := m.sup.ReconcileComponent(ctx, comp.Name()); err != nil {
		fail("запуск", err)
		return
	}
	if err := m.store.SetInstancePhase(ctx, name, store.PhaseReady); err != nil {
		fail("база ядра", err)
		return
	}
	if mod.Data.Access == "service" && len(serviceSpheres) > 0 {
		_ = m.syncGate(ctx)
		if err := m.setGateServiceSpheres(ctx, name, serviceSpheres); err != nil {
			fail("служебные сферы", err)
			return
		}
	} else {
		m.markGateDirty()
		_ = m.syncGate(ctx)
	}
	m.sup.Record(ctx, comp.Name(), system.KindInstalled, mod.ID+" "+mod.Version, nil)
}

func (m *Manager) verifyImageManifest(ctx context.Context, name string, mod *manifest.Manifest) error {
	cname := m.sup.ContainerName(componentName(name)) + "-manifest"
	_ = m.docker.ContainerRemove(ctx, cname, true)
	_, err := m.docker.ContainerCreate(ctx, cname, container.CreateRequest{
		Config: &container.Config{
			Image:  mod.Image,
			Labels: m.sup.Labels("module", "manifest-check"),
		},
		HostConfig: &container.HostConfig{
			NetworkMode: "none",
			SecurityOpt: []string{"no-new-privileges"},
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = m.docker.ContainerRemove(context.WithoutCancel(ctx), cname, true) }()
	b, err := m.docker.ContainerFile(ctx, cname, dockerproxy.ManifestPath)
	if err != nil {
		return err
	}
	inImg, err := manifest.ParseYAML(b)
	if err != nil {
		return err
	}
	return manifest.SameAsImage(mod, inImg)
}

func (m *Manager) ensureInternetNetwork(ctx context.Context) error {
	netName := m.internetNetwork()
	_, err := m.docker.NetworkInspect(ctx, netName)
	if err == nil {
		return nil
	}
	if !errors.Is(err, docker.ErrNotFound) {
		return err
	}
	return m.docker.NetworkCreate(ctx, network.CreateRequest{
		Name:     netName,
		Driver:   "bridge",
		Internal: false,
		Labels:   m.sup.Labels("system", "internet"),
	})
}

func (m *Manager) internetNetwork() string { return m.install + "-internet" }
func (m *Manager) volumeName(name string) string {
	return m.sup.ContainerName(componentName(name))
}
func (m *Manager) instancesVolume() string { return m.install + "-instances" }
func (m *Manager) pgHost() string {
	if m.pg == nil {
		return ""
	}
	return m.pg.Host()
}

func (m *Manager) volumeLabels(name string) map[string]string {
	l := m.sup.Labels("module", componentName(name))
	l["alterme.instance"] = name
	return l
}

func componentName(instance string) string { return "mod-" + instance }

// List returns summaries of all installed (and installing/removing) instances.
func (m *Manager) List(ctx context.Context) ([]Summary, error) {
	rows, err := m.store.Instances(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Summary, 0, len(rows))
	for _, r := range rows {
		s, _ := m.summaryOf(r)
		out = append(out, s)
	}
	return out, nil
}

// Get returns full details of one instance.
func (m *Manager) Get(ctx context.Context, name string) (Detail, error) {
	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return Detail{}, ErrInstanceNotFound
	}
	if err != nil {
		return Detail{}, err
	}
	man, err := manifest.Parse(r.Manifest)
	if err != nil {
		return Detail{}, err
	}
	sum, checks := m.summaryOf(r)
	var cfg map[string]any
	_ = json.Unmarshal(r.Config, &cfg)
	if cfg == nil {
		cfg = map[string]any{}
	}
	secVals, err := m.store.InstanceSecrets(ctx, name)
	if err != nil {
		return Detail{}, err
	}
	secStates := make([]SecretState, 0, len(man.Secrets))
	for _, s := range man.Secrets {
		_, isSet := secVals[s.Key]
		secStates = append(secStates, SecretState{
			Key:   s.Key,
			Title: s.Title,
			Setup: s.Setup,
			Set:   isSet,
		})
	}
	var serviceSpheres []string
	if man.Data.Access == "service" {
		if sp, gerr := m.getGateServiceSpheres(ctx, name); gerr == nil {
			serviceSpheres = sp
		}
	}
	var places []PlaceUsage
	if pl, gerr := m.getGateInstanceUsage(ctx, name); gerr == nil {
		places = pl
	}
	var registry *AIRegistry
	if man.ID == "ai-router" {
		rows, err := m.store.Instances(ctx)
		if err != nil {
			return Detail{}, err
		}
		registry, err = aiRegistry(rows)
		if err != nil {
			return Detail{}, err
		}
		spheres, err := m.GateSpheres(ctx)
		registry.Spheres = spheres
		registry.SpheresUnavailable = err != nil
	}
	return Detail{
		Summary:        sum,
		AIRegistry:     registry,
		DataAccess:     man.Data.Access,
		ServiceSpheres: serviceSpheres,
		Places:         places,
		Checks:         checks,
		Config:         cfg,
		ConfigSchema:   man.Config,
		Secrets:        secStates,
		Rights:         manifest.Consent(man),
		UIPages:        publicUIPages(r, man, sum.State),
	}, nil
}

func (m *Manager) summaryOf(r store.Instance) (Summary, []Check) {
	sum := Summary{
		Name:            r.Name,
		PendingRestored: r.PendingRestored,
		Module:          r.Module,
		Version:         r.Version,
		Phase:           r.Phase,
		Desired:         r.Desired,
	}
	if r.Phase != store.PhaseReady {
		sum.State = system.StateStarting
		sum.Status = r.Phase
		return sum, []Check{}
	}
	if r.Op != "" {
		sum.Phase = r.Op
		sum.Status = r.Op
		return sum, []Check{}
	}

	supSt, ok := m.sup.Status(componentName(r.Name))
	if ok {
		sum.State = supSt.State
		sum.Since = supSt.Since
		sum.Message = supSt.Message
	} else {
		sum.State = system.StateUnknown
	}

	if r.Desired == store.DesiredStopped {
		sum.Status = "stopped"
		return sum, []Check{}
	}

	now := m.now().UTC()
	m.pulseMu.Lock()
	defer m.pulseMu.Unlock()
	ps := m.pulses[r.Name]
	startedAt := m.started[r.Name]
	if startedAt.IsZero() && sum.Since != nil {
		startedAt = *sum.Since
	}

	var checks []Check
	if ps != nil {
		checks = slices.Clone(ps.checks)
	}
	if checks == nil {
		checks = []Check{}
	}

	switch {
	case sum.State == system.StateFailing || (ps != nil && ps.failing):
		sum.Status = "failing"
	case ps != nil && !ps.at.Before(startedAt):
		if now.Sub(ps.at) > pulseTimeout {
			sum.Status = "silent"
			if sum.Message == "" {
				sum.Message = "нет пульса"
			}
		} else {
			sum.Status = ps.status
			if ps.message != "" {
				sum.Message = ps.message
			}
		}
	case !startedAt.IsZero() && now.Sub(startedAt) > firstPulseGrace:
		sum.Status = "silent"
		if sum.Message == "" {
			sum.Message = "нет пульса"
		}
	default:
		sum.Status = "starting"
	}
	return sum, checks
}

// A module may still be running while the restarted core rebuilds its
// supervisor. Do not silently save settings without notifying that module.
func (m *Manager) settingsTargetRunning(r store.Instance) (bool, error) {
	if r.Desired == store.DesiredStopped {
		return false, nil
	}
	st, ok := m.sup.Status(componentName(r.Name))
	if !ok || st.State == system.StateUnknown {
		return false, ErrBusy
	}
	return st.State == system.StateRunning || st.State == system.StateStarting, nil
}

// UpdateConfig validates and writes new settings, notifying a running module
// on sys.<name>.config.changed and restarting only when required.
func (m *Manager) UpdateConfig(ctx context.Context, name string, raw map[string]any) (bool, error) {
	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return false, ErrInstanceNotFound
	}
	if err != nil {
		return false, err
	}
	if r.Phase != store.PhaseReady {
		return false, ErrInstalling
	}
	if r.Op != "" {
		return false, ErrBusy
	}
	man, err := manifest.Parse(r.Manifest)
	if err != nil {
		return false, err
	}
	cleanCfg, err := validateModuleConfig(man, raw)
	if err != nil {
		return false, err
	}
	cfgBytes, err := json.Marshal(cleanCfg)
	if err != nil {
		return false, err
	}
	running, err := m.settingsTargetRunning(r)
	if err != nil {
		return false, err
	}
	if err := WriteConfigFile(m.instancesDir, name, cfgBytes); err != nil {
		return false, err
	}
	if err := m.store.SetInstanceConfig(ctx, name, cfgBytes); err != nil {
		return false, err
	}

	if !running {
		m.sup.Record(ctx, componentName(name), system.KindConfigApplied, "настройки сохранены", nil)
		return false, nil
	}

	needRestart := true
	if nc, err := m.bus.Core(); err == nil && nc.IsConnected() {
		rctx, cancel := context.WithTimeout(ctx, configTimeout)
		reply, rerr := nc.RequestWithContext(rctx, "sys."+name+".config.changed", []byte("{}"))
		cancel()
		if rerr == nil {
			status := reply.Header.Get("alter-status")
			var ans struct {
				Restart bool `json:"restart"`
			}
			if (status == "" || status == "ok") && json.Unmarshal(reply.Data, &ans) == nil && !ans.Restart {
				needRestart = false
			}
		}
	}
	if needRestart {
		if err := m.sup.Restart(ctx, componentName(name), system.KindConfigApplied, "применены настройки с перезапуском"); err != nil {
			return true, err
		}
		m.pulseMu.Lock()
		m.started[name] = m.now().UTC()
		m.pulseMu.Unlock()
		return true, nil
	}
	m.sup.Record(ctx, componentName(name), system.KindConfigApplied, "применены настройки без перезапуска", nil)
	return false, nil
}

// UpdateSecrets saves updated secret values, writes them to disk and restarts
// a running instance.
func (m *Manager) UpdateSecrets(ctx context.Context, name string, input map[string]string) error {
	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return ErrInstanceNotFound
	}
	if err != nil {
		return err
	}
	if r.Phase != store.PhaseReady {
		return ErrInstalling
	}
	if r.Op != "" {
		return ErrBusy
	}
	man, err := manifest.Parse(r.Manifest)
	if err != nil {
		return err
	}
	allowed := map[string]bool{}
	for _, s := range man.Secrets {
		allowed[s.Key] = true
	}
	updates := map[string][]byte{}
	for k, v := range input {
		if !allowed[k] {
			return fmt.Errorf("%w: неизвестный секрет %q", ErrInvalidSecret, k)
		}
		if v == "" {
			return fmt.Errorf("%w: секрет %q не может быть пустым", ErrInvalidSecret, k)
		}
		updates[k] = []byte(v)
	}
	if len(updates) == 0 {
		return fmt.Errorf("%w: не передано ни одного секрета", ErrInvalidSecret)
	}
	running, err := m.settingsTargetRunning(r)
	if err != nil {
		return err
	}
	if err := m.store.PutInstanceSecrets(ctx, name, updates, m.now().UTC()); err != nil {
		return err
	}
	allSecrets, err := m.store.InstanceSecrets(ctx, name)
	if err != nil {
		return err
	}
	if err := WriteSecretsFiles(m.instancesDir, name, allSecrets); err != nil {
		return err
	}
	if running {
		if err := m.sup.Restart(ctx, componentName(name), system.KindRestarted, "обновлены секреты"); err != nil {
			return err
		}
		m.pulseMu.Lock()
		m.started[name] = m.now().UTC()
		m.pulseMu.Unlock()
	}
	return nil
}

// StartInstance sets desired state to running and reconciles the container.
func (m *Manager) StartInstance(ctx context.Context, name string) error {
	return m.setDesired(ctx, name, store.DesiredRunning)
}

// StopInstance sets desired state to stopped and stops the container.
func (m *Manager) StopInstance(ctx context.Context, name string) error {
	return m.setDesired(ctx, name, store.DesiredStopped)
}

func (m *Manager) setDesired(ctx context.Context, name, desired string) error {
	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return ErrInstanceNotFound
	}
	if err != nil {
		return err
	}
	if r.Phase != store.PhaseReady {
		return ErrInstalling
	}
	if r.Op != "" {
		return ErrBusy
	}
	if desired == store.DesiredRunning {
		if _, registered := m.sup.Status(componentName(name)); !registered || !m.busReady(name) {
			return ErrBusy
		}
	}
	if err := m.store.SetInstanceDesired(ctx, name, desired); err != nil {
		return err
	}
	man, err := manifest.Parse(r.Manifest)
	if err != nil {
		return err
	}
	r.Desired = desired
	m.ensureComponentRegistered(ctx, r, man)
	if desired == store.DesiredRunning {
		m.pulseMu.Lock()
		m.started[name] = m.now().UTC()
		m.pulseMu.Unlock()
	}
	if err := m.sup.ReconcileComponent(ctx, componentName(name)); err != nil {
		return err
	}
	m.markGateDirty()
	_ = m.syncGate(ctx)
	return nil
}

// Remove deletes an instance and all of its resources after confirming its name.
func (m *Manager) Remove(ctx context.Context, name, confirm string) error {
	if confirm != name || name == "" {
		return ErrBadConfirm
	}
	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return ErrInstanceNotFound
	}
	if err != nil {
		return err
	}
	if r.Phase == store.PhaseInstalling {
		return ErrInstalling
	}
	if r.Op != "" {
		return ErrBusy
	}
	if err := m.store.SetInstancePhase(ctx, name, store.PhaseRemoving); err != nil {
		return err
	}
	man, _ := manifest.Parse(r.Manifest)
	if err := m.purge(ctx, name, man); err != nil {
		return err
	}
	m.sup.Record(ctx, componentName(name), system.KindRemoved, r.Module+" "+r.Version, nil)
	return nil
}

// purge removes every resource of an instance, tolerating missing items so it
// cleanly rolls back partial installs and retries partial removals.
func (m *Manager) purge(ctx context.Context, name string, man *manifest.Manifest) error {
	compName := componentName(name)
	m.sup.Remove(compName)

	cname := m.sup.ContainerName(compName)
	if m.docker != nil {
		_ = m.docker.ContainerStop(ctx, cname, system.StopTimeout)
		if err := m.docker.ContainerRemove(ctx, cname, true); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return err
		}
		_ = m.docker.ContainerRemove(ctx, cname+"-manifest", true)
	}

	if err := m.cleanupBus(ctx, name, man); err != nil {
		m.logger.Warn("cleanup instance bus", "instance", name, "err", err)
	}

	if err := RemoveFiles(m.instancesDir, name); err != nil {
		return err
	}
	m.removeBackupsDir(name)

	if m.docker != nil && (man == nil || man.Storage.Volume) {
		if err := m.docker.VolumeRemove(ctx, m.volumeName(name)); err != nil && !errors.Is(err, docker.ErrNotFound) {
			return err
		}
	}

	if m.pg != nil && (man == nil || man.Storage.Database) {
		if err := dropDatabase(ctx, m.pg, name); err != nil {
			m.logger.Warn("drop module database", "instance", name, "err", err)
		}
	}

	if err := m.store.DeleteInstance(ctx, name, natsconf.ModuleUser(name)); err != nil {
		return err
	}
	if m.bus != nil {
		_ = m.bus.Apply(ctx)
	}

	m.pulseMu.Lock()
	delete(m.pulses, name)
	delete(m.started, name)
	delete(m.users, name)
	delete(m.busSync, name)
	m.pulseMu.Unlock()
	m.markGateDirty()
	_ = m.syncGate(ctx)
	return nil
}

// Logs returns the last tail lines of the instance container's stdout/stderr.
func (m *Manager) Logs(ctx context.Context, name string, tail int) (string, error) {
	if _, err := m.store.Instance(ctx, name); errors.Is(err, store.ErrNotFound) {
		return "", ErrInstanceNotFound
	} else if err != nil {
		return "", err
	}
	if tail <= 0 {
		tail = defaultLogsTail
	}
	if tail > maxLogsTail {
		tail = maxLogsTail
	}
	if m.docker == nil {
		return "", nil
	}
	b, err := m.docker.ContainerLogs(ctx, m.sup.ContainerName(componentName(name)), tail)
	if errors.Is(err, docker.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (m *Manager) buildComponent(name string, man *manifest.Manifest, user string, wantRun bool) (*moduleComponent, error) {
	mem, cpus, err := ParseResources(man.Resources)
	if err != nil {
		return nil, err
	}
	return &moduleComponent{
		mgr:         m,
		name:        name,
		man:         man,
		user:        user,
		memory:      mem,
		nanoCPUs:    cpus,
		wantRunning: wantRun,
	}, nil
}

type moduleComponent struct {
	mgr         *Manager
	name        string
	man         *manifest.Manifest
	user        string
	memory      int64
	nanoCPUs    int64
	wantRunning bool
}

func (c *moduleComponent) Name() string { return componentName(c.name) }

func (c *moduleComponent) Image() system.Image {
	repo, digest, ok := strings.Cut(c.man.Image, "@")
	if !ok {
		return system.Image{Name: c.man.Image}
	}
	return system.Image{Name: repo, Tag: c.man.Version, Digest: digest}
}

func (c *moduleComponent) Volumes() []string {
	if !c.man.Storage.Volume {
		return nil
	}
	return []string{c.mgr.volumeName(c.name)}
}

func (c *moduleComponent) Role() string { return "module" }

func (c *moduleComponent) ExtraLabels() map[string]string {
	return map[string]string{"alterme.instance": c.name}
}

func (c *moduleComponent) Grace() time.Duration { return firstPulseGrace }

func (c *moduleComponent) WantRunning() bool {
	r, err := c.mgr.store.Instance(context.Background(), c.name)
	if err == nil {
		return r.Desired == store.DesiredRunning
	}
	return c.wantRunning
}

func (c *moduleComponent) ExtraNetworks() []string {
	if len(c.man.Network.Internet) == 0 {
		return nil
	}
	return []string{c.mgr.internetNetwork()}
}

func (c *moduleComponent) Spec() container.CreateRequest {
	pids := int64(256)
	mounts := []mount.Mount{
		{
			Type:          mount.TypeVolume,
			Source:        c.mgr.instancesVolume(),
			Target:        "/run/alterme",
			ReadOnly:      true,
			VolumeOptions: &mount.VolumeOptions{Subpath: c.name},
		},
	}
	if c.man.Storage.Volume {
		mounts = append(mounts, mount.Mount{
			Type:   mount.TypeVolume,
			Source: c.mgr.volumeName(c.name),
			Target: "/data",
		})
	}
	return container.CreateRequest{
		Config: &container.Config{
			User: c.user,
			Env:  []string{"ALTERME_RUN=/run/alterme"},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    container.NetworkMode(c.mgr.install),
			RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			LogConfig:      container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
			ReadonlyRootfs: true,
			Tmpfs:          map[string]string{"/tmp": "size=64m,mode=1777"},
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges"},
			Resources: container.Resources{
				Memory:    c.memory,
				NanoCPUs:  c.nanoCPUs,
				PidsLimit: &pids,
			},
			Mounts: mounts,
		},
	}
}

func (c *moduleComponent) Prepare(context.Context, bool) error { return nil }

func (c *moduleComponent) BeforeCreate(ctx context.Context) error {
	if len(c.man.Network.Internet) > 0 && c.mgr.docker != nil {
		if err := c.mgr.ensureInternetNetwork(ctx); err != nil {
			return err
		}
	}
	if !c.man.Storage.Volume {
		return nil
	}
	return c.mgr.sup.Chown(ctx, c.mgr.volumeName(c.name), c.user)
}

func (c *moduleComponent) Check(context.Context) error {
	now := c.mgr.now().UTC()
	c.mgr.pulseMu.Lock()
	defer c.mgr.pulseMu.Unlock()
	ps := c.mgr.pulses[c.name]
	startedAt := c.mgr.started[c.name]

	if ps == nil || ps.at.Before(startedAt) {
		return errors.New("нет пульса")
	}
	if now.Sub(ps.at) > pulseTimeout {
		return errors.New("пульс пропал")
	}
	if ps.status == "failing" {
		if ps.message != "" {
			return errors.New(ps.message)
		}
		return errors.New("модуль сообщил о сбое")
	}
	return nil
}
