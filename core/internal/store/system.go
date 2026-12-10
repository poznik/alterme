package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// NATSUser is a key pair of the bus kept by the core. The seed never leaves
// the core database except into a credentials file of its owner.
type NATSUser struct {
	Name      string
	Account   string
	PublicKey string
	Seed      []byte
	CreatedAt time.Time
}

// NATSUsers returns every bus user, ordered by name.
func (s *Store) NATSUsers(ctx context.Context) ([]NATSUser, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT name, account, public_key, seed, created_at FROM nats_users ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("store: nats users: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []NATSUser
	for rows.Next() {
		var u NATSUser
		var created int64
		if err := rows.Scan(&u.Name, &u.Account, &u.PublicKey, &u.Seed, &created); err != nil {
			return nil, fmt.Errorf("store: nats users: %w", err)
		}
		u.CreatedAt = fromUnix(created)
		out = append(out, u)
	}
	return out, rows.Err()
}

// PutNATSUser inserts a bus user or replaces the keys of an existing one.
func (s *Store) PutNATSUser(ctx context.Context, u NATSUser) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO nats_users (name, account, public_key, seed, created_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (name) DO UPDATE SET account = excluded.account, public_key = excluded.public_key,
		   seed = excluded.seed, created_at = excluded.created_at`,
		u.Name, u.Account, u.PublicKey, u.Seed, unix(u.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: put nats user: %w", err)
	}
	return nil
}

// ComponentSecret returns a secret of a system component, creating it with
// generate on first use. The secret is created once even under races.
func (s *Store) ComponentSecret(ctx context.Context, name string, now time.Time, generate func() ([]byte, error)) ([]byte, error) {
	var v []byte
	err := s.db.QueryRowContext(ctx, "SELECT value FROM component_secrets WHERE name = ?", name).Scan(&v)
	if err == nil {
		return v, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: component secret: %w", err)
	}
	if v, err = generate(); err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO component_secrets (name, value, created_at) VALUES (?, ?, ?) ON CONFLICT (name) DO NOTHING`,
		name, v, unix(now)); err != nil {
		return nil, fmt.Errorf("store: component secret: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM component_secrets WHERE name = ?", name).Scan(&v); err != nil {
		return nil, fmt.Errorf("store: component secret: %w", err)
	}
	return v, nil
}

// ComponentEvent is an entry of the incident log of system components.
type ComponentEvent struct {
	ID        int64     `json:"id"`
	At        time.Time `json:"at"`
	Component string    `json:"component"`
	Kind      string    `json:"kind"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Message   string    `json:"message"`
}

// AddComponentEvent appends to the incident log.
func (s *Store) AddComponentEvent(ctx context.Context, e ComponentEvent) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO component_events (at, component, kind, exit_code, message) VALUES (?, ?, ?, ?, ?)`,
		e.At.UnixMilli(), e.Component, e.Kind, e.ExitCode, e.Message)
	if err != nil {
		return 0, fmt.Errorf("store: add component event: %w", err)
	}
	return res.LastInsertId()
}

// ComponentEvents returns up to limit events, newest first, older than the
// event with id before when before > 0.
func (s *Store) ComponentEvents(ctx context.Context, limit int, before int64) ([]ComponentEvent, error) {
	q := "SELECT id, at, component, kind, exit_code, message FROM component_events"
	args := []any{}
	if before > 0 {
		q += " WHERE id < ?"
		args = append(args, before)
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: component events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []ComponentEvent{}
	for rows.Next() {
		var e ComponentEvent
		var at int64
		var code sql.NullInt64
		if err := rows.Scan(&e.ID, &at, &e.Component, &e.Kind, &code, &e.Message); err != nil {
			return nil, fmt.Errorf("store: component events: %w", err)
		}
		e.At = time.UnixMilli(at).UTC()
		if code.Valid {
			c := int(code.Int64)
			e.ExitCode = &c
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// HasComponentEvents reports whether the log has any event of a component.
func (s *Store) HasComponentEvents(ctx context.Context, component string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		"SELECT count(*) FROM (SELECT 1 FROM component_events WHERE component = ? LIMIT 1)", component).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("store: has component events: %w", err)
	}
	return n > 0, nil
}

// DeleteComponentEventsBefore removes events older than t.
func (s *Store) DeleteComponentEventsBefore(ctx context.Context, t time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM component_events WHERE at < ?", t.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("store: delete component events: %w", err)
	}
	return res.RowsAffected()
}
