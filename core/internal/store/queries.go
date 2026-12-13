package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrNotFound means no row matched.
	ErrNotFound = errors.New("store: not found")
	// ErrOwnerExists means the installation already has an owner.
	ErrOwnerExists = errors.New("store: owner exists")
	// ErrBadCode means the setup code does not match the stored one.
	ErrBadCode = errors.New("store: setup code does not match")
)

// Role of an account.
const (
	RoleOwner  = "owner"
	RoleMember = "member"
)

// Account is a person who can sign in to the core.
type Account struct {
	ID           int64
	Login        string
	Role         string
	PasswordHash string
	CreatedAt    time.Time
	PasswordAt   time.Time
}

// Session is a signed-in browser.
type Session struct {
	TokenHash []byte
	AccountID int64
	CreatedAt time.Time
	SeenAt    time.Time
	UserAgent string
}

// SnapshotKey is the public half of the key derived from the snapshot
// password, with the derivation parameters and salt.
type SnapshotKey struct {
	PublicKey []byte
	KDF       string
	CreatedAt time.Time
}

func unix(t time.Time) int64 { return t.Unix() }

func fromUnix(s int64) time.Time { return time.Unix(s, 0).UTC() }

// HasOwner reports whether the owner has registered.
func (s *Store) HasOwner(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM accounts WHERE role = 'owner'").Scan(&n)
	if err != nil {
		return false, fmt.Errorf("store: has owner: %w", err)
	}
	return n > 0, nil
}

// ReplaceSetupCode stores a new setup code hash in place of the old one. It
// fails with ErrOwnerExists once the owner has registered.
func (s *Store) ReplaceSetupCode(ctx context.Context, hash []byte, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: setup code: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var owners int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM accounts WHERE role = 'owner'").Scan(&owners); err != nil {
		return fmt.Errorf("store: setup code: %w", err)
	}
	if owners > 0 {
		return ErrOwnerExists
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO setup_code (id, code_hash, created_at) VALUES (1, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET code_hash = excluded.code_hash, created_at = excluded.created_at`,
		hash, unix(now))
	if err != nil {
		return fmt.Errorf("store: setup code: %w", err)
	}
	return tx.Commit()
}

// CheckSetupCode reports whether hash matches the stored setup code.
func (s *Store) CheckSetupCode(ctx context.Context, hash []byte) (bool, error) {
	var stored []byte
	err := s.db.QueryRowContext(ctx, "SELECT code_hash FROM setup_code WHERE id = 1").Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: check setup code: %w", err)
	}
	return subtle.ConstantTimeCompare(stored, hash) == 1, nil
}

// RegisterOwner creates the owner in one transaction: it checks the setup
// code again, inserts the account and the snapshot key, deletes the code and
// opens the first session. The unique owner index stops a second owner even
// when two registrations race.
func (s *Store) RegisterOwner(ctx context.Context, codeHash []byte, acc Account, key SnapshotKey, sess Session) (Account, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Account{}, fmt.Errorf("store: register owner: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var owners int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM accounts WHERE role = 'owner'").Scan(&owners); err != nil {
		return Account{}, fmt.Errorf("store: register owner: %w", err)
	}
	if owners > 0 {
		return Account{}, ErrOwnerExists
	}

	var stored []byte
	err = tx.QueryRowContext(ctx, "SELECT code_hash FROM setup_code WHERE id = 1").Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrBadCode
	}
	if err != nil {
		return Account{}, fmt.Errorf("store: register owner: %w", err)
	}
	if subtle.ConstantTimeCompare(stored, codeHash) != 1 {
		return Account{}, ErrBadCode
	}

	acc.Role = RoleOwner
	res, err := tx.ExecContext(ctx,
		`INSERT INTO accounts (login, role, password_hash, created_at, password_at) VALUES (?, ?, ?, ?, ?)`,
		acc.Login, acc.Role, acc.PasswordHash, unix(acc.CreatedAt), unix(acc.PasswordAt))
	if err != nil {
		return Account{}, fmt.Errorf("store: register owner: %w", err)
	}
	if acc.ID, err = res.LastInsertId(); err != nil {
		return Account{}, fmt.Errorf("store: register owner: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO snapshot_key (id, public_key, kdf, created_at) VALUES (1, ?, ?, ?)`,
		key.PublicKey, key.KDF, unix(key.CreatedAt)); err != nil {
		return Account{}, fmt.Errorf("store: register owner: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM setup_code"); err != nil {
		return Account{}, fmt.Errorf("store: register owner: %w", err)
	}
	sess.AccountID = acc.ID
	if err := insertSession(ctx, tx, sess); err != nil {
		return Account{}, err
	}
	if err := tx.Commit(); err != nil {
		return Account{}, fmt.Errorf("store: register owner: %w", err)
	}
	return acc, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func insertSession(ctx context.Context, db execer, sess Session) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, account_id, created_at, seen_at, user_agent) VALUES (?, ?, ?, ?, ?)`,
		sess.TokenHash, sess.AccountID, unix(sess.CreatedAt), unix(sess.SeenAt), sess.UserAgent)
	if err != nil {
		return fmt.Errorf("store: insert session: %w", err)
	}
	return nil
}

// CreateSession stores a new session.
func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	return insertSession(ctx, s.db, sess)
}

const accountColumns = "id, login, role, password_hash, created_at, password_at"

type scanner interface{ Scan(dest ...any) error }

func scanAccount(row scanner, extra ...any) (Account, error) {
	var a Account
	var created, pwAt int64
	dest := append([]any{&a.ID, &a.Login, &a.Role, &a.PasswordHash, &created, &pwAt}, extra...)
	if err := row.Scan(dest...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Account{}, ErrNotFound
		}
		return Account{}, fmt.Errorf("store: scan account: %w", err)
	}
	a.CreatedAt, a.PasswordAt = fromUnix(created), fromUnix(pwAt)
	return a, nil
}

// AccountByLogin finds an account by its login.
func (s *Store) AccountByLogin(ctx context.Context, login string) (Account, error) {
	return scanAccount(s.db.QueryRowContext(ctx,
		"SELECT "+accountColumns+" FROM accounts WHERE login = ?", login))
}

// SessionAccount finds a session by its token hash together with its account.
func (s *Store) SessionAccount(ctx context.Context, tokenHash []byte) (Session, Account, error) {
	var created, seen int64
	sess := Session{TokenHash: tokenHash}
	row := s.db.QueryRowContext(ctx,
		`SELECT a.id, a.login, a.role, a.password_hash, a.created_at, a.password_at,
		        s.created_at, s.seen_at, s.user_agent
		 FROM sessions s JOIN accounts a ON a.id = s.account_id
		 WHERE s.token_hash = ?`, tokenHash)
	acc, err := scanAccount(row, &created, &seen, &sess.UserAgent)
	if err != nil {
		return Session{}, Account{}, err
	}
	sess.AccountID = acc.ID
	sess.CreatedAt, sess.SeenAt = fromUnix(created), fromUnix(seen)
	return sess, acc, nil
}

// TouchSession records that the session was used at now.
func (s *Store) TouchSession(ctx context.Context, tokenHash []byte, now time.Time) error {
	if _, err := s.db.ExecContext(ctx,
		"UPDATE sessions SET seen_at = ? WHERE token_hash = ?", unix(now), tokenHash); err != nil {
		return fmt.Errorf("store: touch session: %w", err)
	}
	return nil
}

// DeleteSession ends one session.
func (s *Store) DeleteSession(ctx context.Context, tokenHash []byte) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE token_hash = ?", tokenHash); err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	return nil
}

// DeleteAccountSessions ends every session of an account except keep, which
// may be nil.
func (s *Store) DeleteAccountSessions(ctx context.Context, accountID int64, keep []byte) error {
	if keep == nil {
		keep = []byte{}
	}
	if _, err := s.db.ExecContext(ctx,
		"DELETE FROM sessions WHERE account_id = ? AND token_hash != ?", accountID, keep); err != nil {
		return fmt.Errorf("store: delete sessions: %w", err)
	}
	return nil
}

// DeleteExpiredSessions removes sessions idle since before idleBefore or
// created before createdBefore.
func (s *Store) DeleteExpiredSessions(ctx context.Context, idleBefore, createdBefore time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		"DELETE FROM sessions WHERE seen_at < ? OR created_at < ?", unix(idleBefore), unix(createdBefore))
	if err != nil {
		return 0, fmt.Errorf("store: delete expired sessions: %w", err)
	}
	return res.RowsAffected()
}

// UpdatePassword sets a new password hash and ends every other session of the
// account in one transaction.
func (s *Store) UpdatePassword(ctx context.Context, accountID int64, hash string, now time.Time, keep []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: update password: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		"UPDATE accounts SET password_hash = ?, password_at = ? WHERE id = ?", hash, unix(now), accountID); err != nil {
		return fmt.Errorf("store: update password: %w", err)
	}
	if keep == nil {
		keep = []byte{}
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM sessions WHERE account_id = ? AND token_hash != ?", accountID, keep); err != nil {
		return fmt.Errorf("store: update password: %w", err)
	}
	return tx.Commit()
}

// SnapshotKey returns the stored snapshot public key.
func (s *Store) SnapshotKey(ctx context.Context) (SnapshotKey, error) {
	var k SnapshotKey
	var created int64
	err := s.db.QueryRowContext(ctx,
		"SELECT public_key, kdf, created_at FROM snapshot_key WHERE id = 1").Scan(&k.PublicKey, &k.KDF, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return SnapshotKey{}, ErrNotFound
	}
	if err != nil {
		return SnapshotKey{}, fmt.Errorf("store: snapshot key: %w", err)
	}
	k.CreatedAt = fromUnix(created)
	return k, nil
}

// UpdateSnapshotKey replaces the stored snapshot public key.
func (s *Store) UpdateSnapshotKey(ctx context.Context, key SnapshotKey) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE snapshot_key SET public_key = ?, kdf = ?, created_at = ? WHERE id = 1`,
		key.PublicKey, key.KDF, unix(key.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: update snapshot key: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearSessions removes every browser session (used after restoring a snapshot).
func (s *Store) ClearSessions(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM sessions"); err != nil {
		return fmt.Errorf("store: clear sessions: %w", err)
	}
	return nil
}

// SnapshotSettings holds the automatic snapshot schedule and retention.
type SnapshotSettings struct {
	Enabled       bool
	HourUTC       int
	Keep          int
	LastAutoAt    time.Time
	RetryAutoAt   time.Time
	LastAutoError string
}

// SnapshotSettings returns the stored snapshot schedule and retention.
func (s *Store) SnapshotSettings(ctx context.Context) (SnapshotSettings, error) {
	var out SnapshotSettings
	var enabled int
	var last, retry int64
	err := s.db.QueryRowContext(ctx,
		"SELECT enabled, hour_utc, keep, last_auto_at, retry_auto_at, last_auto_error FROM snapshot_settings WHERE id = 1").
		Scan(&enabled, &out.HourUTC, &out.Keep, &last, &retry, &out.LastAutoError)
	if err != nil {
		return out, fmt.Errorf("store: snapshot settings: %w", err)
	}
	out.Enabled = enabled != 0
	if last > 0 {
		out.LastAutoAt = fromUnix(last)
	}
	if retry > 0 {
		out.RetryAutoAt = fromUnix(retry)
	}
	return out, nil
}

// UpdateSnapshotSettings saves schedule and retention settings.
func (s *Store) UpdateSnapshotSettings(ctx context.Context, enabled bool, hourUTC, keep int) error {
	en := 0
	if enabled {
		en = 1
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE snapshot_settings SET enabled = ?1, hour_utc = ?2, keep = ?3,
		 retry_auto_at = CASE WHEN ?1 = 1 AND hour_utc = ?2 THEN retry_auto_at ELSE 0 END,
		 last_auto_error = CASE WHEN ?1 = 1 AND hour_utc = ?2 THEN last_auto_error ELSE '' END
		 WHERE id = 1`,
		en, hourUTC, keep); err != nil {
		return fmt.Errorf("store: update snapshot settings: %w", err)
	}
	return nil
}

// SetAutoSnapshotRetry records a failure only if the schedule is still active.
func (s *Store) SetAutoSnapshotRetry(ctx context.Context, hourUTC int, at time.Time, message string) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE snapshot_settings SET retry_auto_at = ?, last_auto_error = ?
		 WHERE id = 1 AND enabled = 1 AND hour_utc = ?`, unix(at), message, hourUTC); err != nil {
		return fmt.Errorf("store: set auto snapshot retry: %w", err)
	}
	return nil
}

// ClearSnapshotRetry discards a retry belonging to the source installation.
func (s *Store) ClearSnapshotRetry(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "UPDATE snapshot_settings SET retry_auto_at = 0, last_auto_error = '' WHERE id = 1")
	return err
}

// Snapshot describes a saved encrypted installation snapshot archive.
type Snapshot struct {
	ID             string
	Filename       string
	Kind           string
	SizeBytes      int64
	KeyFingerprint string
	CreatedAt      time.Time
}

// AddSnapshot stores metadata of a created snapshot.
func (s *Store) AddSnapshot(ctx context.Context, sn Snapshot) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO snapshots (id, filename, kind, size_bytes, key_fingerprint, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		sn.ID, sn.Filename, sn.Kind, sn.SizeBytes, sn.KeyFingerprint, unix(sn.CreatedAt)); err != nil {
		return fmt.Errorf("store: add snapshot: %w", err)
	}
	if sn.Kind == "auto" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE snapshot_settings SET last_auto_at = ?, retry_auto_at = 0, last_auto_error = '' WHERE id = 1`,
			unix(sn.CreatedAt)); err != nil {
			return fmt.Errorf("store: record successful snapshot: %w", err)
		}
	}
	return tx.Commit()
}

// Snapshots lists saved snapshots, newest first.
func (s *Store) Snapshots(ctx context.Context) ([]Snapshot, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, filename, kind, size_bytes, key_fingerprint, created_at FROM snapshots ORDER BY created_at DESC, id DESC")
	if err != nil {
		return nil, fmt.Errorf("store: snapshots: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Snapshot
	for rows.Next() {
		var sn Snapshot
		var at int64
		if err := rows.Scan(&sn.ID, &sn.Filename, &sn.Kind, &sn.SizeBytes, &sn.KeyFingerprint, &at); err != nil {
			return nil, fmt.Errorf("store: snapshots: %w", err)
		}
		sn.CreatedAt = fromUnix(at)
		out = append(out, sn)
	}
	return out, rows.Err()
}

// Snapshot returns one snapshot by id or ErrNotFound.
func (s *Store) Snapshot(ctx context.Context, id string) (Snapshot, error) {
	var sn Snapshot
	var at int64
	err := s.db.QueryRowContext(ctx,
		"SELECT id, filename, kind, size_bytes, key_fingerprint, created_at FROM snapshots WHERE id = ?", id).
		Scan(&sn.ID, &sn.Filename, &sn.Kind, &sn.SizeBytes, &sn.KeyFingerprint, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return sn, ErrNotFound
	}
	if err != nil {
		return sn, fmt.Errorf("store: snapshot: %w", err)
	}
	sn.CreatedAt = fromUnix(at)
	return sn, nil
}

// DeleteSnapshot deletes a snapshot record by id.
func (s *Store) DeleteSnapshot(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM snapshots WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("store: delete snapshot: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Timezone returns the stored installation timezone; empty means the default.
func (s *Store) Timezone(ctx context.Context) (string, error) {
	var tz string
	if err := s.db.QueryRowContext(ctx, "SELECT timezone FROM installation_settings WHERE id = 1").Scan(&tz); err != nil {
		return "", fmt.Errorf("store: installation timezone: %w", err)
	}
	return tz, nil
}

// SetTimezone stores the installation timezone; empty restores the default.
func (s *Store) SetTimezone(ctx context.Context, tz string) error {
	if _, err := s.db.ExecContext(ctx, "UPDATE installation_settings SET timezone = ? WHERE id = 1", tz); err != nil {
		return fmt.Errorf("store: set installation timezone: %w", err)
	}
	return nil
}
