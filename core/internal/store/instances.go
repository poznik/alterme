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

// Instance operation states.
const (
	OpNone        = ""
	OpUpdating    = "updating"
	OpRollingBack = "rolling_back"
)

// Instance is an installed module.
type Instance struct {
	Name            string
	Module          string
	Version         string
	Manifest        []byte // JSON from the index
	Phase           string
	Desired         string
	Config          []byte // JSON object
	RightsSHA256    string
	ConsentedAt     time.Time
	DBPassword      []byte
	ProxyKey        []byte `json:"-"`
	Op              string
	PendingRestored bool
	RestoreID       string `json:"-"`
	CreatedAt       time.Time
}

const instanceCols = `name, module, version, manifest, phase, desired, config, rights_sha256,
	consented_at, db_password, proxy_key, op, pending_restored, restore_id, created_at`

func scanInstance(row scanner) (Instance, error) {
	var in Instance
	var consented, created int64
	var pending int
	err := row.Scan(&in.Name, &in.Module, &in.Version, &in.Manifest, &in.Phase, &in.Desired, &in.Config,
		&in.RightsSHA256, &consented, &in.DBPassword, &in.ProxyKey, &in.Op, &pending, &in.RestoreID, &created)
	in.ConsentedAt, in.CreatedAt = fromUnix(consented), fromUnix(created)
	in.PendingRestored = pending != 0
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
	_, err = tx.ExecContext(ctx, `INSERT INTO instances (`+instanceCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		CASE WHEN ? THEN lower(hex(randomblob(16))) ELSE '' END, ?)`,
		in.Name, in.Module, in.Version, in.Manifest, in.Phase, in.Desired, in.Config, in.RightsSHA256,
		unix(in.ConsentedAt), in.DBPassword, in.ProxyKey, in.Op, boolInt(in.PendingRestored), in.PendingRestored, unix(in.CreatedAt))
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

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SetInstanceOp sets the maintenance operation on an instance.
func (s *Store) SetInstanceOp(ctx context.Context, name, op string) error {
	return s.updateInstance(ctx, name, "op = ?", op)
}

// ClearAllInstanceOps resets any interrupted maintenance operations at startup.
func (s *Store) ClearAllInstanceOps(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, "UPDATE instances SET op = '' WHERE op != ''")
	if err != nil {
		return 0, fmt.Errorf("store: clear instance ops: %w", err)
	}
	return res.RowsAffected()
}

// AcknowledgeRestored ignores duplicate replies and replies to an earlier restore.
func (s *Store) AcknowledgeRestored(ctx context.Context, name, restoreID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE instances SET pending_restored = 0, restore_id = ''
		WHERE name = ? AND phase = 'ready' AND pending_restored = 1 AND restore_id = ? AND restore_id <> ''`, name, restoreID)
	if err != nil {
		return false, fmt.Errorf("store: acknowledge restored: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MarkAllReadyPendingRestored marks all ready instances as needing a restored signal.
func (s *Store) MarkAllReadyPendingRestored(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: mark pending restored: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "DELETE FROM instances WHERE phase IN ('installing', 'removing')"); err != nil {
		return fmt.Errorf("store: mark pending restored: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE instances SET op = '', pending_restored = 1,
		restore_id = lower(hex(randomblob(16))) WHERE phase = 'ready'`); err != nil {
		return fmt.Errorf("store: mark pending restored: %w", err)
	}
	return tx.Commit()
}

// ApplyInstanceState atomically updates an instance's version, manifest, config,
// consent, passwords, op, and secrets (used by update and rollback).
// Only a rollback to a pending backup requests a fresh signal. The instance
// passed by the caller may predate an acknowledgement, so ignore its flag.
func (s *Store) ApplyInstanceState(ctx context.Context, in Instance, secrets map[string][]byte, now time.Time, requeueRestored bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: apply instance state: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE instances SET version = ?, manifest = ?, config = ?, rights_sha256 = ?,
		 consented_at = ?, db_password = ?, proxy_key = ?, op = ? WHERE name = ?`,
		in.Version, in.Manifest, in.Config, in.RightsSHA256,
		unix(in.ConsentedAt), in.DBPassword, in.ProxyKey, in.Op, in.Name)
	if err != nil {
		return fmt.Errorf("store: apply instance state: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if requeueRestored {
		if _, err := tx.ExecContext(ctx, `UPDATE instances SET pending_restored = 1,
			restore_id = lower(hex(randomblob(16))) WHERE name = ?`, in.Name); err != nil {
			return fmt.Errorf("store: requeue restored: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM instance_secrets WHERE instance = ?", in.Name); err != nil {
		return fmt.Errorf("store: clear instance secrets: %w", err)
	}
	for k, v := range secrets {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO instance_secrets (instance, key, value, updated_at) VALUES (?, ?, ?, ?)",
			in.Name, k, v, unix(now)); err != nil {
			return fmt.Errorf("store: apply instance secret: %w", err)
		}
	}
	return tx.Commit()
}

// InstanceBackup is a saved rollback point taken before an instance update.
type InstanceBackup struct {
	ID              string
	Instance        string
	Module          string
	Version         string
	Manifest        []byte
	Config          []byte
	Secrets         []byte // JSON map[string]string
	RightsSHA256    string
	ConsentedAt     time.Time
	ServiceSpheres  string // JSON array
	HasDB           bool
	HasVolume       bool
	PendingRestored bool
	SizeBytes       int64
	CreatedAt       time.Time
}

const instanceBackupCols = `id, instance, module, version, manifest, config, secrets, rights_sha256,
	consented_at, service_spheres, has_db, has_volume, size_bytes, created_at, pending_restored`

func scanInstanceBackup(row scanner) (InstanceBackup, error) {
	var b InstanceBackup
	var consented, created int64
	var hasDB, hasVol int
	err := row.Scan(&b.ID, &b.Instance, &b.Module, &b.Version, &b.Manifest, &b.Config, &b.Secrets,
		&b.RightsSHA256, &consented, &b.ServiceSpheres, &hasDB, &hasVol, &b.SizeBytes, &created, &b.PendingRestored)
	b.ConsentedAt, b.CreatedAt = fromUnix(consented), fromUnix(created)
	b.HasDB, b.HasVolume = hasDB != 0, hasVol != 0
	return b, err
}

// AddInstanceBackup stores a rollback point for an instance.
func (s *Store) AddInstanceBackup(ctx context.Context, b InstanceBackup) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO instance_backups (`+instanceBackupCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ID, b.Instance, b.Module, b.Version, b.Manifest, b.Config, b.Secrets, b.RightsSHA256,
		unix(b.ConsentedAt), b.ServiceSpheres, boolInt(b.HasDB), boolInt(b.HasVolume), b.SizeBytes, unix(b.CreatedAt), boolInt(b.PendingRestored))
	if err != nil {
		return fmt.Errorf("store: add instance backup: %w", err)
	}
	return nil
}

// InstanceBackups lists rollback points of an instance, newest first.
func (s *Store) InstanceBackups(ctx context.Context, instance string) ([]InstanceBackup, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+instanceBackupCols+" FROM instance_backups WHERE instance = ? ORDER BY created_at DESC, id DESC", instance)
	if err != nil {
		return nil, fmt.Errorf("store: instance backups: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []InstanceBackup
	for rows.Next() {
		b, err := scanInstanceBackup(rows)
		if err != nil {
			return nil, fmt.Errorf("store: instance backups: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// InstanceBackup returns one rollback point of an instance.
func (s *Store) InstanceBackup(ctx context.Context, instance, id string) (InstanceBackup, error) {
	b, err := scanInstanceBackup(s.db.QueryRowContext(ctx,
		"SELECT "+instanceBackupCols+" FROM instance_backups WHERE instance = ? AND id = ?", instance, id))
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	if err != nil {
		return b, fmt.Errorf("store: instance backup: %w", err)
	}
	return b, nil
}

// DeleteInstanceBackup removes one rollback point row by id.
func (s *Store) DeleteInstanceBackup(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM instance_backups WHERE id = ?", id); err != nil {
		return fmt.Errorf("store: delete instance backup: %w", err)
	}
	return nil
}
