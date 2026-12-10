package system

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/nats-io/nats.go"

	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/natsconf"
	"github.com/poznik/alterme/core/internal/store"
)

// nonroot is the user of the core image; NATS runs as it too.
const nonroot = "65532:65532"

var logConfig = container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}}

// Store is what the components need of the core database.
type Store interface {
	natsconf.Store
	ComponentSecret(ctx context.Context, name string, now time.Time, generate func() ([]byte, error)) ([]byte, error)
}

// NATS is the bus component.
type NATS struct {
	sup     *Supervisor
	docker  Docker
	st      Store
	confDir string // the directory the core writes nats.conf to

	mu        sync.Mutex
	users     []store.NATSUser
	core, sys *nats.Conn
	dirty     bool // the file changed while NATS ran and is not reloaded yet
}

// NewNATS returns the bus component. confDir is shared with NATS through the
// <install>-nats-conf volume.
func NewNATS(sup *Supervisor, d Docker, st Store, confDir string) *NATS {
	return &NATS{sup: sup, docker: d, st: st, confDir: confDir}
}

func (n *NATS) Name() string { return "nats" }

func (n *NATS) Image() Image { return NATSImage }

func (n *NATS) dataVolume() string { return n.sup.ContainerName("nats") }

func (n *NATS) confVolume() string { return n.sup.ContainerName("nats-conf") }

func (n *NATS) Volumes() []string { return []string{n.dataVolume()} }

// URL is the address of the bus inside the installation network.
func (n *NATS) URL() string { return "nats://" + n.sup.ContainerName("nats") + ":4222" }

func (n *NATS) Spec() container.CreateRequest {
	return container.CreateRequest{
		Config: &container.Config{
			User: nonroot,
			Cmd:  []string{"-c", "/etc/nats/" + natsconf.FileName},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    container.NetworkMode(n.sup.cfg.Install),
			RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			LogConfig:      logConfig,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges"},
			ReadonlyRootfs: true,
			Resources:      container.Resources{Memory: 384 << 20},
			Mounts: []mount.Mount{
				{Type: mount.TypeVolume, Source: n.dataVolume(), Target: "/data"},
				{Type: mount.TypeVolume, Source: n.confVolume(), Target: "/etc/nats", ReadOnly: true},
			},
		},
	}
}

// Prepare writes nats.conf from the database and reloads a running server
// whose file changed.
func (n *NATS) Prepare(ctx context.Context, running bool) error {
	users, err := natsconf.EnsureUsers(ctx, n.st, n.sup.cfg.Now())
	if err != nil {
		return err
	}
	changed, err := natsconf.Write(n.confDir, natsconf.Render(users, natsconf.DefaultSettings))
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.users = users
	if changed && running {
		n.dirty = true
	}
	dirty, sys := n.dirty, n.sys
	n.mu.Unlock()

	if !dirty || !running || sys == nil || !sys.IsConnected() {
		return nil
	}
	if err := natsconf.Reload(ctx, sys); err != nil {
		n.sup.Record(ctx, n.Name(), KindReloadFailed, err.Error(), nil)
		return err
	}
	n.mu.Lock()
	n.dirty = false
	n.mu.Unlock()
	n.sup.Record(ctx, n.Name(), KindReloaded, "настройки шины перечитаны без перезапуска", nil)
	return nil
}

// BeforeCreate makes the fresh data volume writable for the nonroot user:
// a new volume belongs to root, and the NATS image has no shell to fix it.
// A one-shot container of the pinned Postgres image changes the owner.
func (n *NATS) BeforeCreate(ctx context.Context) error {
	n.mu.Lock()
	n.dirty = false // a new server reads the current file at start
	n.mu.Unlock()

	name := n.sup.ContainerName("nats-init")
	if err := n.docker.ContainerRemove(ctx, name, true); err != nil && !errors.Is(err, docker.ErrNotFound) {
		return err
	}
	if err := n.sup.EnsureImage(ctx, PostgresImage.Ref()); err != nil {
		return err
	}
	_, err := n.docker.ContainerCreate(ctx, name, container.CreateRequest{
		Config: &container.Config{
			Image:      PostgresImage.Ref(),
			User:       "0:0",
			Entrypoint: []string{"chown", nonroot, "/data"},
			Labels:     n.sup.Labels("system", "nats-init"),
		},
		HostConfig: &container.HostConfig{
			NetworkMode: "none",
			SecurityOpt: []string{"no-new-privileges"},
			Mounts:      []mount.Mount{{Type: mount.TypeVolume, Source: n.dataVolume(), Target: "/data"}},
		},
	})
	if err != nil {
		return fmt.Errorf("nats-init: %w", err)
	}
	defer func() { _ = n.docker.ContainerRemove(context.WithoutCancel(ctx), name, true) }()
	if err := n.docker.ContainerStart(ctx, name); err != nil {
		return fmt.Errorf("nats-init: %w", err)
	}
	code, err := n.docker.ContainerWait(ctx, name)
	if err != nil {
		return fmt.Errorf("nats-init: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("nats-init: exit code %d", code)
	}
	return nil
}

// conns opens the connections of the core once the users are known.
func (n *NATS) conns() (core, sys *nats.Conn, err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.core != nil && n.sys != nil {
		return n.core, n.sys, nil
	}
	cu, ok1 := natsconf.User(n.users, natsconf.UserCore)
	su, ok2 := natsconf.User(n.users, natsconf.UserSys)
	if !ok1 || !ok2 {
		return nil, nil, errors.New("учётки шины ещё не созданы")
	}
	if n.core == nil {
		if n.core, err = natsconf.Connect(n.URL(), cu, "alterme-core"); err != nil {
			return nil, nil, err
		}
	}
	if n.sys == nil {
		if n.sys, err = natsconf.Connect(n.URL(), su, "alterme-core-sys"); err != nil {
			return nil, nil, err
		}
	}
	return n.core, n.sys, nil
}

// Check: the core is connected to the bus and the server and JetStream are
// healthy.
func (n *NATS) Check(ctx context.Context) error {
	core, sys, err := n.conns()
	if err != nil {
		return err
	}
	if !core.IsConnected() || !sys.IsConnected() {
		return errors.New("ядро не подключено к шине")
	}
	return natsconf.Healthz(ctx, sys)
}

// Close closes the connections of the core.
func (n *NATS) Close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range []*nats.Conn{n.core, n.sys} {
		if c != nil {
			c.Close()
		}
	}
	n.core, n.sys = nil, nil
}

// Postgres is the database component.
type Postgres struct {
	sup     *Supervisor
	st      Store
	confDir string // the directory the core writes the password file to
}

// NewPostgres returns the database component. confDir is shared with
// Postgres through the <install>-postgres-conf volume.
func NewPostgres(sup *Supervisor, st Store, confDir string) *Postgres {
	return &Postgres{sup: sup, st: st, confDir: confDir}
}

const (
	superuserSecret   = "postgres.superuser"
	superuserFile     = "superuser-password"
	postgresConfMount = "/run/alterme"
)

func (p *Postgres) Name() string { return "postgres" }

func (p *Postgres) Image() Image { return PostgresImage }

func (p *Postgres) Volumes() []string { return []string{p.sup.ContainerName("postgres")} }

func (p *Postgres) Spec() container.CreateRequest {
	return container.CreateRequest{
		Config: &container.Config{
			// A path, not the password: the environment shows in docker inspect.
			Env: []string{"POSTGRES_PASSWORD_FILE=" + postgresConfMount + "/" + superuserFile},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:   container.NetworkMode(p.sup.cfg.Install),
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			LogConfig:     logConfig,
			SecurityOpt:   []string{"no-new-privileges"},
			ShmSize:       128 << 20,
			Resources:     container.Resources{Memory: 512 << 20},
			Mounts: []mount.Mount{
				// pg18 keeps data in a per-version subdirectory of this path.
				{Type: mount.TypeVolume, Source: p.sup.ContainerName("postgres"), Target: "/var/lib/postgresql"},
				{Type: mount.TypeVolume, Source: p.sup.ContainerName("postgres-conf"), Target: postgresConfMount, ReadOnly: true},
			},
		},
	}
}

func (p *Postgres) password(ctx context.Context) (string, error) {
	v, err := p.st.ComponentSecret(ctx, superuserSecret, p.sup.cfg.Now(), func() ([]byte, error) {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		return []byte(base64.RawURLEncoding.EncodeToString(b)), nil
	})
	return string(v), err
}

// Prepare writes the superuser password file. Postgres reads it only at the
// first initdb, but the file stays in step with the database.
func (p *Postgres) Prepare(ctx context.Context, _ bool) error {
	pw, err := p.password(ctx)
	if err != nil {
		return err
	}
	path := filepath.Join(p.confDir, superuserFile)
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, []byte(pw)) {
		return nil
	}
	tmp := path + ".tmp"
	// 0644: Postgres reads it as its own user; only the core and Postgres
	// mount this volume.
	if err := os.WriteFile(tmp, []byte(pw), 0o644); err != nil {
		return fmt.Errorf("postgres password file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("postgres password file: %w", err)
	}
	return nil
}

func (p *Postgres) BeforeCreate(context.Context) error { return nil }

// Check runs SELECT 1 as the superuser.
func (p *Postgres) Check(ctx context.Context) error {
	pw, err := p.password(ctx)
	if err != nil {
		return err
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword("postgres", pw),
		Host:     p.sup.ContainerName("postgres") + ":5432",
		Path:     "/postgres",
		RawQuery: "sslmode=disable&connect_timeout=5",
	}
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		return fmt.Errorf("подключение к Postgres: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var one int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("SELECT 1: %w", err)
	}
	return nil
}
