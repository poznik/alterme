package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// CatalogIndex is the last catalog index the core loaded.
type CatalogIndex struct {
	Source    string
	Body      []byte
	SHA256    string
	FetchedAt time.Time
	Error     string // the last failed load; empty after a good one
}

// CatalogIndex returns the stored index; ErrNotFound before the first load.
func (s *Store) CatalogIndex(ctx context.Context) (CatalogIndex, error) {
	var c CatalogIndex
	var at int64
	err := s.db.QueryRowContext(ctx,
		"SELECT source, body, sha256, fetched_at, error FROM catalog_index WHERE id = 1").
		Scan(&c.Source, &c.Body, &c.SHA256, &at, &c.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, fmt.Errorf("store: catalog index: %w", err)
	}
	c.FetchedAt = fromUnix(at)
	return c, nil
}

// PutCatalogIndex stores a loaded index.
func (s *Store) PutCatalogIndex(ctx context.Context, c CatalogIndex) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO catalog_index (id, source, body, sha256, fetched_at, error) VALUES (1, ?, ?, ?, ?, '')
		 ON CONFLICT (id) DO UPDATE SET source = excluded.source, body = excluded.body,
		   sha256 = excluded.sha256, fetched_at = excluded.fetched_at, error = ''`,
		c.Source, c.Body, c.SHA256, unix(c.FetchedAt))
	if err != nil {
		return fmt.Errorf("store: put catalog index: %w", err)
	}
	return nil
}

// SetCatalogError records a failed load; the stored index stays.
func (s *Store) SetCatalogError(ctx context.Context, source, msg string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO catalog_index (id, source, body, sha256, fetched_at, error) VALUES (1, ?, '', '', ?, ?)
		 ON CONFLICT (id) DO UPDATE SET error = excluded.error`,
		source, unix(at), msg)
	if err != nil {
		return fmt.Errorf("store: catalog error: %w", err)
	}
	return nil
}

// Instance phases.
const (
	PhaseInstalling = "installing"
	PhaseReady      = "ready"
	PhaseRemoving   = "removing"
)

// Desired states of an instance.
const (
	DesiredRunning = "running"
	DesiredStopped = "stopped"
)

// Instance is an installed module.
type Instance struct {
	Name         string
	Module       string
	Version      string
	Manifest     []byte // JSON from the index
	Phase        string
	Desired      string
	Config       []byte // JSON object
	RightsSHA256 string
	ConsentedAt  time.Time
	DBPassword   []byte
	ProxyKey     []byte `json:"-"`
	CreatedAt    time.Time
}

const instanceCols = `name, module, version, manifest, phase, desired, config, rights_sha256,
	consented_at, db_password, proxy_key, created_at`

func scanInstance(row scanner) (Instance, error) {
	var in Instance
	var consented, created int64
	err := row.Scan(&in.Name, &in.Module, &in.Version, &in.Manifest, &in.Phase, &in.Desired, &in.Config,
		&in.RightsSHA256, &consented, &in.DBPassword, &in.ProxyKey, &created)
	in.ConsentedAt, in.CreatedAt = fromUnix(consented), fromUnix(created)
	return in, err
}

// ErrExists means an instance of that name is installed already.
var ErrExists = errors.New("store: exists")

// AddInstance records a new instance with its secrets in one transaction.
func (s *Store) AddInstance(ctx context.Context, in Instance, secrets map[string][]byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: add instance: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM instances WHERE name = ?", in.Name).Scan(&n); err != nil {
		return fmt.Errorf("store: add instance: %w", err)
	}
	if n > 0 {
		return ErrExists
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO instances (`+instanceCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.Name, in.Module, in.Version, in.Manifest, in.Phase, in.Desired, in.Config, in.RightsSHA256,
		unix(in.ConsentedAt), in.DBPassword, in.ProxyKey, unix(in.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: add instance: %w", err)
	}
	for k, v := range secrets {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO instance_secrets (instance, key, value, updated_at) VALUES (?, ?, ?, ?)",
			in.Name, k, v, unix(in.CreatedAt)); err != nil {
			return fmt.Errorf("store: add instance secret: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: add instance: %w", err)
	}
	return nil
}

// Instances returns every instance, ordered by name.
func (s *Store) Instances(ctx context.Context) ([]Instance, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+instanceCols+" FROM instances ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("store: instances: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Instance
	for rows.Next() {
		in, err := scanInstance(rows)
		if err != nil {
			return nil, fmt.Errorf("store: instances: %w", err)
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// Instance returns one instance or ErrNotFound.
func (s *Store) Instance(ctx context.Context, name string) (Instance, error) {
	in, err := scanInstance(s.db.QueryRowContext(ctx, "SELECT "+instanceCols+" FROM instances WHERE name = ?", name))
	if errors.Is(err, sql.ErrNoRows) {
		return in, ErrNotFound
	}
	if err != nil {
		return in, fmt.Errorf("store: instance: %w", err)
	}
	return in, nil
}

func (s *Store) updateInstance(ctx context.Context, name, set string, args ...any) error {
	res, err := s.db.ExecContext(ctx, "UPDATE instances SET "+set+" WHERE name = ?", append(args, name)...)
	if err != nil {
		return fmt.Errorf("store: update instance: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetInstancePhase moves an instance to a phase.
func (s *Store) SetInstancePhase(ctx context.Context, name, phase string) error {
	return s.updateInstance(ctx, name, "phase = ?", phase)
}

// SetInstanceDesired sets whether an instance should run.
func (s *Store) SetInstanceDesired(ctx context.Context, name, desired string) error {
	return s.updateInstance(ctx, name, "desired = ?", desired)
}

// SetInstanceConfig replaces the settings of an instance.
func (s *Store) SetInstanceConfig(ctx context.Context, name string, config []byte) error {
	return s.updateInstance(ctx, name, "config = ?", config)
}

// SetInstanceDBPassword keeps the password of the instance's database role.
func (s *Store) SetInstanceDBPassword(ctx context.Context, name string, pw []byte) error {
	return s.updateInstance(ctx, name, "db_password = ?", pw)
}

// EnsureInstanceProxyKey initializes the key of a pre-existing UI instance once.
func (s *Store) EnsureInstanceProxyKey(ctx context.Context, name string, key []byte) ([]byte, error) {
	var stored []byte
	err := s.db.QueryRowContext(ctx, `UPDATE instances SET proxy_key = coalesce(proxy_key, ?)
		WHERE name = ? RETURNING proxy_key`, key, name).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: initialize instance proxy key: %w", err)
	}
	return stored, nil
}

// DeleteInstance removes an instance, its secrets and its bus user.
func (s *Store) DeleteInstance(ctx context.Context, name, natsUser string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: delete instance: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "DELETE FROM instances WHERE name = ?", name); err != nil {
		return fmt.Errorf("store: delete instance: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM nats_users WHERE name = ?", natsUser); err != nil {
		return fmt.Errorf("store: delete instance user: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: delete instance: %w", err)
	}
	return nil
}

// DeleteNATSUser removes a bus user.
func (s *Store) DeleteNATSUser(ctx context.Context, name string) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM nats_users WHERE name = ?", name); err != nil {
		return fmt.Errorf("store: delete nats user: %w", err)
	}
	return nil
}

// InstanceSecrets returns the secrets of an instance by key.
func (s *Store) InstanceSecrets(ctx context.Context, name string) (map[string][]byte, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT key, value FROM instance_secrets WHERE instance = ?", name)
	if err != nil {
		return nil, fmt.Errorf("store: instance secrets: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]byte{}
	for rows.Next() {
		var k string
		var v []byte
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("store: instance secrets: %w", err)
		}
		out[k] = v
	}
	return out, rows.Err()
}

// PutInstanceSecrets sets secrets of an instance.
func (s *Store) PutInstanceSecrets(ctx context.Context, name string, secrets map[string][]byte, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: put secrets: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for k, v := range secrets {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO instance_secrets (instance, key, value, updated_at) VALUES (?, ?, ?, ?)
			 ON CONFLICT (instance, key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			name, k, v, unix(now)); err != nil {
			return fmt.Errorf("store: put secret: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: put secrets: %w", err)
	}
	return nil
}
