package gate

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Domain errors returned by Store.
var (
	ErrNotFound       = errors.New("gate: не найдено")
	ErrBadInput       = errors.New("gate: некорректные данные")
	ErrConflict       = errors.New("gate: уже существует")
	ErrOwnerProtected = errors.New("gate: владельца удалить нельзя")
	ErrTooNew         = errors.New("gate: database is newer than this binary")
)

// SphereInUseError indicates a sphere cannot be deleted because references exist.
type SphereInUseError struct {
	ID     string
	UsedBy []string
}

func (e *SphereInUseError) Error() string {
	return fmt.Sprintf("сфера %q используется: %s", e.ID, strings.Join(e.UsedBy, ", "))
}

var (
	sphereIDRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	memberIDRe = regexp.MustCompile(`^m_[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`)
	placeIDRe  = regexp.MustCompile(`^pl_[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`)
)

// ValidSphereID validates a sphere identifier.
func ValidSphereID(id string) error {
	if id == "" || len(id) > 24 || !sphereIDRe.MatchString(id) {
		return fmt.Errorf("%w: идентификатор сферы — до 24 знаков (латиница в нижнем регистре, цифры, дефис)", ErrBadInput)
	}
	return nil
}

// ValidMemberID validates a member identifier.
func ValidMemberID(id string) error {
	if id == "" || len(id) > 32 || !memberIDRe.MatchString(id) {
		return fmt.Errorf("%w: идентификатор участника должен начинаться с m_ (до 32 знаков)", ErrBadInput)
	}
	return nil
}

// ValidPlaceID validates a place identifier.
func ValidPlaceID(id string) error {
	if id == "" || len(id) > 32 || !placeIDRe.MatchString(id) {
		return fmt.Errorf("%w: идентификатор места должен начинаться с pl_ (до 32 знаков)", ErrBadInput)
	}
	return nil
}

// Sphere is an access domain label.
type Sphere struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
}

// MemberAccount binds a member to an account ID in a channel instance.
type MemberAccount struct {
	Channel string `json:"channel"`
	Account string `json:"account"`
}

// Member is a person using AlterMe.
type Member struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	IsOwner   bool            `json:"is_owner"`
	Read      []string        `json:"read"`
	Write     []string        `json:"write"`
	Acts      []string        `json:"acts"`
	Accounts  []MemberAccount `json:"accounts"`
	CreatedAt time.Time       `json:"created_at"`
}

// Place is a conversation location (DM, group, topic) served by a channel and assistant.
type Place struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Channel   string    `json:"channel"`
	Address   string    `json:"address"`
	Assistant string    `json:"assistant,omitempty"`
	Write     []string  `json:"write"`
	Members   []string  `json:"members"`
	Read      []string  `json:"read"` // computed intersection of place members' read spheres
	CreatedAt time.Time `json:"created_at"`
}

// PlaceMemberView is a member entry in rpc.gate.v1.places.list.
type PlaceMemberView struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Accounts []string `json:"accounts"`
}

// PlaceView is a place entry in rpc.gate.v1.places.list.
type PlaceView struct {
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	Channel   string            `json:"channel"`
	Address   string            `json:"address"`
	Assistant string            `json:"assistant,omitempty"`
	Read      []string          `json:"read"`
	Write     []string          `json:"write"`
	Members   []PlaceMemberView `json:"members"`
}

// InstanceInfo is the gatekeeper's cached view of an installed module instance.
type InstanceInfo struct {
	Name       string    `json:"name"`
	DataAccess string    `json:"data_access"`
	DataOwner  bool      `json:"data_owner"`
	IsChannel  bool      `json:"is_channel"`
	IsDelivery bool      `json:"is_delivery"`
	Acts       []string  `json:"acts"`
	Running    bool      `json:"running"`
	NKey       string    `json:"nkey,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// InstanceUsage lists places referencing an instance.
type InstanceUsage struct {
	ChannelPlaces   []Place `json:"channel_places"`
	AssistantPlaces []Place `json:"assistant_places"`
}

// PassLogEntry is one row of pass_log.
type PassLogEntry struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"`
	Source string    `json:"source"`
	Member string    `json:"member,omitempty"`
	Place  string    `json:"place,omitempty"`
	Result string    `json:"result"`
	Reason string    `json:"reason,omitempty"`
	JTI    string    `json:"jti,omitempty"`
	Read   []string  `json:"read"`
	Write  []string  `json:"write"`
	Acts   []string  `json:"acts"`
}

// Store is the gatekeeper's SQLite storage (/data/gate.db).
type Store struct {
	db *sql.DB
}

// Open opens or creates gate.db and applies migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Set("_txlock", "immediate")
	dsn := (&url.URL{Scheme: "file", Opaque: path, RawQuery: q.Encode()}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("gate store: open: %w", err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes gate.db.
func (s *Store) Close() error { return s.db.Close() }

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		name := e.Name()
		num, _, ok := strings.Cut(name, "_")
		if !ok || !strings.HasSuffix(name, ".sql") {
			return nil, fmt.Errorf("gate: bad migration name %q", name)
		}
		v, err := strconv.Atoi(num)
		if err != nil {
			return nil, fmt.Errorf("gate: bad migration name %q", name)
		}
		body, err := fs.ReadFile(migrationFiles, "migrations/"+name)
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, name: name, sql: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i, m := range out {
		if m.version != i+1 {
			return nil, fmt.Errorf("gate: migration %q out of sequence", m.name)
		}
	}
	return out, nil
}

func (s *Store) migrate(ctx context.Context) error {
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}
	var current int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("gate: user_version: %w", err)
	}
	if current > len(migrations) {
		return fmt.Errorf("%w: db=%d binary=%d", ErrTooNew, current, len(migrations))
	}
	for _, m := range migrations[current:] {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("gate: migrate %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("gate: migrate %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("gate: migrate %s: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("gate: migrate %s: %w", m.name, err)
		}
	}
	return nil
}

// --- Keys ---

// EnsureKey creates an initial Ed25519 signing key when none exists.
func (s *Store) EnsureKey(ctx context.Context, now time.Time) (KeyRecord, error) {
	k, err := s.SigningKey(ctx)
	if err == nil {
		return k, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return KeyRecord{}, err
	}
	gen, err := GenerateKey(now)
	if err != nil {
		return KeyRecord{}, err
	}
	_, err = s.db.ExecContext(ctx,
		"INSERT OR IGNORE INTO gate_keys (kid, private_key, created_at, retire_at) VALUES (?, ?, ?, NULL)",
		gen.KID, gen.PrivateKey, gen.CreatedAt.Unix())
	if err != nil {
		return KeyRecord{}, fmt.Errorf("gate: insert key: %w", err)
	}
	return s.SigningKey(ctx)
}

// SigningKey returns the current active signing key (retire_at IS NULL).
func (s *Store) SigningKey(ctx context.Context) (KeyRecord, error) {
	var k KeyRecord
	var created int64
	err := s.db.QueryRowContext(ctx,
		"SELECT kid, private_key, created_at FROM gate_keys WHERE retire_at IS NULL ORDER BY created_at DESC LIMIT 1",
	).Scan(&k.KID, &k.PrivateKey, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return KeyRecord{}, ErrNotFound
	}
	if err != nil {
		return KeyRecord{}, fmt.Errorf("gate: signing key: %w", err)
	}
	k.CreatedAt = time.Unix(created, 0).UTC()
	return k, nil
}

// RotateKey creates a new active signing key. When urgent is true, previous
// keys are removed immediately; otherwise they remain valid in JWKS for grace.
func (s *Store) RotateKey(ctx context.Context, urgent bool, now time.Time, grace time.Duration) (KeyRecord, error) {
	gen, err := GenerateKey(now)
	if err != nil {
		return KeyRecord{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return KeyRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if urgent {
		if _, err := tx.ExecContext(ctx, "DELETE FROM gate_keys"); err != nil {
			return KeyRecord{}, err
		}
	} else {
		retire := now.Add(grace).Unix()
		if _, err := tx.ExecContext(ctx, "UPDATE gate_keys SET retire_at = ? WHERE retire_at IS NULL", retire); err != nil {
			return KeyRecord{}, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO gate_keys (kid, private_key, created_at, retire_at) VALUES (?, ?, ?, NULL)",
		gen.KID, gen.PrivateKey, gen.CreatedAt.Unix()); err != nil {
		return KeyRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return KeyRecord{}, err
	}
	return gen, nil
}

// ListKeys prunes retired keys older than now and returns all active and retiring keys.
func (s *Store) ListKeys(ctx context.Context, now time.Time) ([]KeyRecord, error) {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM gate_keys WHERE retire_at IS NOT NULL AND retire_at <= ?", now.Unix()); err != nil {
		return nil, fmt.Errorf("gate: prune keys: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT kid, private_key, created_at, retire_at FROM gate_keys ORDER BY (retire_at IS NOT NULL), created_at DESC")
	if err != nil {
		return nil, fmt.Errorf("gate: list keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []KeyRecord
	for rows.Next() {
		var k KeyRecord
		var created int64
		var retire sql.NullInt64
		if err := rows.Scan(&k.KID, &k.PrivateKey, &created, &retire); err != nil {
			return nil, err
		}
		k.CreatedAt = time.Unix(created, 0).UTC()
		if retire.Valid {
			t := time.Unix(retire.Int64, 0).UTC()
			k.RetireAt = &t
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// --- Spheres ---

// Spheres lists all spheres ordered by creation and ID.
func (s *Store) Spheres(ctx context.Context) ([]Sphere, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, title, created_at FROM spheres ORDER BY created_at, id")
	if err != nil {
		return nil, fmt.Errorf("gate: spheres: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Sphere{}
	for rows.Next() {
		var sp Sphere
		var created int64
		if err := rows.Scan(&sp.ID, &sp.Title, &created); err != nil {
			return nil, err
		}
		sp.CreatedAt = time.Unix(created, 0).UTC()
		out = append(out, sp)
	}
	return out, rows.Err()
}

// CreateSphere creates a new sphere.
func (s *Store) CreateSphere(ctx context.Context, id, title string, now time.Time) (Sphere, error) {
	if err := ValidSphereID(id); err != nil {
		return Sphere{}, err
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return Sphere{}, fmt.Errorf("%w: название сферы обязательно", ErrBadInput)
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO spheres (id, title, created_at) VALUES (?, ?, ?)", id, title, now.Unix())
	if err != nil {
		if isConstraintErr(err) {
			return Sphere{}, fmt.Errorf("%w: сфера %q уже есть", ErrConflict, id)
		}
		return Sphere{}, err
	}
	return Sphere{ID: id, Title: title, CreatedAt: now.UTC()}, nil
}

// UpdateSphere updates a sphere's display title.
func (s *Store) UpdateSphere(ctx context.Context, id, title string) (Sphere, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return Sphere{}, fmt.Errorf("%w: название сферы обязательно", ErrBadInput)
	}
	res, err := s.db.ExecContext(ctx, "UPDATE spheres SET title = ? WHERE id = ?", title, id)
	if err != nil {
		return Sphere{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return Sphere{}, ErrNotFound
	}
	var created int64
	if err := s.db.QueryRowContext(ctx, "SELECT created_at FROM spheres WHERE id = ?", id).Scan(&created); err != nil {
		return Sphere{}, err
	}
	return Sphere{ID: id, Title: title, CreatedAt: time.Unix(created, 0).UTC()}, nil
}

// DeleteSphere deletes an unused sphere or returns *SphereInUseError.
func (s *Store) DeleteSphere(ctx context.Context, id string) error {
	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM spheres WHERE id = ?", id).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrNotFound
	}
	var usedBy []string
	collect := func(query, prefix string) error {
		rows, err := s.db.QueryContext(ctx, query, id)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				return err
			}
			usedBy = append(usedBy, prefix+v)
		}
		return rows.Err()
	}
	if err := collect("SELECT DISTINCT member FROM member_spheres WHERE sphere = ? ORDER BY member", "участник "); err != nil {
		return err
	}
	if err := collect("SELECT DISTINCT place FROM place_spheres WHERE sphere = ? ORDER BY place", "место "); err != nil {
		return err
	}
	if err := collect("SELECT DISTINCT instance FROM service_spheres WHERE sphere = ? ORDER BY instance", "служба "); err != nil {
		return err
	}
	if len(usedBy) > 0 {
		return &SphereInUseError{ID: id, UsedBy: usedBy}
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM spheres WHERE id = ?", id)
	return err
}

// --- Members ---

// Members returns all members sorted by owner-first, then ID.
func (s *Store) Members(ctx context.Context) ([]Member, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, name, is_owner, acts, created_at FROM members ORDER BY is_owner DESC, id")
	if err != nil {
		return nil, fmt.Errorf("gate: members: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Member
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.loadMemberDetails(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	if out == nil {
		out = []Member{}
	}
	return out, nil
}

// Member returns a single member by ID.
func (s *Store) Member(ctx context.Context, id string) (Member, error) {
	row := s.db.QueryRowContext(ctx, "SELECT id, name, is_owner, acts, created_at FROM members WHERE id = ?", id)
	m, err := scanMember(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Member{}, ErrNotFound
	}
	if err != nil {
		return Member{}, err
	}
	if err := s.loadMemberDetails(ctx, &m); err != nil {
		return Member{}, err
	}
	return m, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMember(r rowScanner) (Member, error) {
	var m Member
	var isOwner int
	var actsRaw string
	var created int64
	if err := r.Scan(&m.ID, &m.Name, &isOwner, &actsRaw, &created); err != nil {
		return Member{}, err
	}
	m.IsOwner = isOwner == 1
	m.CreatedAt = time.Unix(created, 0).UTC()
	m.Acts = decodeStringList(actsRaw)
	return m, nil
}

func (s *Store) loadMemberDetails(ctx context.Context, m *Member) error {
	m.Read = []string{}
	m.Write = []string{}
	m.Accounts = []MemberAccount{}

	rows, err := s.db.QueryContext(ctx, "SELECT sphere, mode FROM member_spheres WHERE member = ? ORDER BY sphere", m.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var sp, mode string
		if err := rows.Scan(&sp, &mode); err != nil {
			_ = rows.Close()
			return err
		}
		if mode == "read" {
			m.Read = append(m.Read, sp)
		} else {
			m.Write = append(m.Write, sp)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}

	arows, err := s.db.QueryContext(ctx, "SELECT channel, account FROM member_accounts WHERE member = ? ORDER BY channel, account", m.ID)
	if err != nil {
		return err
	}
	defer func() { _ = arows.Close() }()
	for arows.Next() {
		var a MemberAccount
		if err := arows.Scan(&a.Channel, &a.Account); err != nil {
			return err
		}
		m.Accounts = append(m.Accounts, a)
	}
	return arows.Err()
}

// CreateMember creates a non-owner member with rights and channel accounts.
func (s *Store) CreateMember(ctx context.Context, m Member, now time.Time) (Member, error) {
	if err := ValidMemberID(m.ID); err != nil {
		return Member{}, err
	}
	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" {
		return Member{}, fmt.Errorf("%w: имя участника обязательно", ErrBadInput)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Member{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureSpheresTx(ctx, tx, m.Read); err != nil {
		return Member{}, err
	}
	if err := ensureSpheresTx(ctx, tx, m.Write); err != nil {
		return Member{}, err
	}
	acts := normalizeList(m.Acts)
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO members (id, name, is_owner, acts, created_at) VALUES (?, ?, 0, ?, ?)",
		m.ID, m.Name, encodeStringList(acts), now.Unix()); err != nil {
		if isConstraintErr(err) {
			return Member{}, fmt.Errorf("%w: участник %q уже есть", ErrConflict, m.ID)
		}
		return Member{}, err
	}
	if err := replaceMemberRelationsTx(ctx, tx, m.ID, m.Read, m.Write, m.Accounts); err != nil {
		return Member{}, err
	}
	if err := tx.Commit(); err != nil {
		return Member{}, err
	}
	return s.Member(ctx, m.ID)
}

// UpdateMember updates a member's name, spheres, acts and channel accounts.
func (s *Store) UpdateMember(ctx context.Context, m Member) (Member, error) {
	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" {
		return Member{}, fmt.Errorf("%w: имя участника обязательно", ErrBadInput)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Member{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureSpheresTx(ctx, tx, m.Read); err != nil {
		return Member{}, err
	}
	if err := ensureSpheresTx(ctx, tx, m.Write); err != nil {
		return Member{}, err
	}
	acts := normalizeList(m.Acts)
	res, err := tx.ExecContext(ctx, "UPDATE members SET name = ?, acts = ? WHERE id = ?", m.Name, encodeStringList(acts), m.ID)
	if err != nil {
		return Member{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return Member{}, ErrNotFound
	}
	if err := replaceMemberRelationsTx(ctx, tx, m.ID, m.Read, m.Write, m.Accounts); err != nil {
		return Member{}, err
	}
	if err := tx.Commit(); err != nil {
		return Member{}, err
	}
	return s.Member(ctx, m.ID)
}

// DeleteMember deletes a non-owner member (and removes them from all places via CASCADE).
func (s *Store) DeleteMember(ctx context.Context, id string) error {
	var isOwner int
	err := s.db.QueryRowContext(ctx, "SELECT is_owner FROM members WHERE id = ?", id).Scan(&isOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if isOwner == 1 {
		return ErrOwnerProtected
	}
	_, err = s.db.ExecContext(ctx, "DELETE FROM members WHERE id = ?", id)
	return err
}

func replaceMemberRelationsTx(ctx context.Context, tx *sql.Tx, memberID string, read, write []string, accounts []MemberAccount) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM member_spheres WHERE member = ?", memberID); err != nil {
		return err
	}
	for _, sp := range normalizeList(read) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO member_spheres (member, sphere, mode) VALUES (?, ?, 'read')", memberID, sp); err != nil {
			return err
		}
	}
	for _, sp := range normalizeList(write) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO member_spheres (member, sphere, mode) VALUES (?, ?, 'write')", memberID, sp); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM member_accounts WHERE member = ?", memberID); err != nil {
		return err
	}
	for _, a := range accounts {
		ch := strings.TrimSpace(a.Channel)
		acc := strings.TrimSpace(a.Account)
		if ch == "" || acc == "" {
			return fmt.Errorf("%w: у аккаунта должны быть канал и id", ErrBadInput)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO member_accounts (member, channel, account) VALUES (?, ?, ?)", memberID, ch, acc); err != nil {
			if isConstraintErr(err) {
				return fmt.Errorf("%w: аккаунт %s в канале %s уже привязан", ErrConflict, acc, ch)
			}
			return err
		}
	}
	return nil
}

// --- Places ---

// Places returns all places with their computed read intersection.
func (s *Store) Places(ctx context.Context) ([]Place, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, title, channel, address, COALESCE(assistant, ''), created_at FROM places ORDER BY created_at, id")
	if err != nil {
		return nil, fmt.Errorf("gate: places: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Place{}
	for rows.Next() {
		var p Place
		var created int64
		if err := rows.Scan(&p.ID, &p.Title, &p.Channel, &p.Address, &p.Assistant, &created); err != nil {
			return nil, err
		}
		p.CreatedAt = time.Unix(created, 0).UTC()
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.loadPlaceDetails(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Place returns one place by ID with its computed read intersection.
func (s *Store) Place(ctx context.Context, id string) (Place, error) {
	var p Place
	var created int64
	err := s.db.QueryRowContext(ctx,
		"SELECT id, title, channel, address, COALESCE(assistant, ''), created_at FROM places WHERE id = ?", id,
	).Scan(&p.ID, &p.Title, &p.Channel, &p.Address, &p.Assistant, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Place{}, ErrNotFound
	}
	if err != nil {
		return Place{}, err
	}
	p.CreatedAt = time.Unix(created, 0).UTC()
	if err := s.loadPlaceDetails(ctx, &p); err != nil {
		return Place{}, err
	}
	return p, nil
}

func (s *Store) loadPlaceDetails(ctx context.Context, p *Place) error {
	p.Write = []string{}
	p.Members = []string{}
	p.Read = []string{}

	srows, err := s.db.QueryContext(ctx, "SELECT sphere FROM place_spheres WHERE place = ? ORDER BY sphere", p.ID)
	if err != nil {
		return err
	}
	for srows.Next() {
		var sp string
		if err := srows.Scan(&sp); err != nil {
			_ = srows.Close()
			return err
		}
		p.Write = append(p.Write, sp)
	}
	if err := srows.Close(); err != nil {
		return err
	}

	mrows, err := s.db.QueryContext(ctx, "SELECT member FROM place_members WHERE place = ? ORDER BY member", p.ID)
	if err != nil {
		return err
	}
	for mrows.Next() {
		var mid string
		if err := mrows.Scan(&mid); err != nil {
			_ = mrows.Close()
			return err
		}
		p.Members = append(p.Members, mid)
	}
	if err := mrows.Close(); err != nil {
		return err
	}

	p.Read, err = s.placeReadSpheres(ctx, p.Members)
	return err
}

func (s *Store) placeReadSpheres(ctx context.Context, memberIDs []string) ([]string, error) {
	if len(memberIDs) == 0 {
		return []string{}, nil
	}
	var inter map[string]bool
	for _, mid := range memberIDs {
		rows, err := s.db.QueryContext(ctx, "SELECT sphere FROM member_spheres WHERE member = ? AND mode = 'read'", mid)
		if err != nil {
			return nil, err
		}
		cur := map[string]bool{}
		for rows.Next() {
			var sp string
			if err := rows.Scan(&sp); err != nil {
				_ = rows.Close()
				return nil, err
			}
			cur[sp] = true
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if inter == nil {
			inter = cur
		} else {
			for sp := range inter {
				if !cur[sp] {
					delete(inter, sp)
				}
			}
		}
	}
	out := make([]string, 0, len(inter))
	for sp := range inter {
		out = append(out, sp)
	}
	sort.Strings(out)
	return out, nil
}

// CreatePlace creates a new place.
func (s *Store) CreatePlace(ctx context.Context, p Place, now time.Time) (Place, error) {
	if err := ValidPlaceID(p.ID); err != nil {
		return Place{}, err
	}
	p.Title = strings.TrimSpace(p.Title)
	p.Channel = strings.TrimSpace(p.Channel)
	p.Address = strings.TrimSpace(p.Address)
	p.Assistant = strings.TrimSpace(p.Assistant)
	if p.Title == "" || p.Channel == "" || p.Address == "" {
		return Place{}, fmt.Errorf("%w: название, канал и адрес в канале обязательны", ErrBadInput)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Place{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureSpheresTx(ctx, tx, p.Write); err != nil {
		return Place{}, err
	}
	if err := ensureMembersTx(ctx, tx, p.Members); err != nil {
		return Place{}, err
	}
	var assistant any
	if p.Assistant != "" {
		assistant = p.Assistant
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO places (id, title, channel, address, assistant, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		p.ID, p.Title, p.Channel, p.Address, assistant, now.Unix()); err != nil {
		if isConstraintErr(err) {
			return Place{}, fmt.Errorf("%w: место %q или адрес (%s, %s) уже есть", ErrConflict, p.ID, p.Channel, p.Address)
		}
		return Place{}, err
	}
	if err := replacePlaceRelationsTx(ctx, tx, p.ID, p.Write, p.Members); err != nil {
		return Place{}, err
	}
	if err := tx.Commit(); err != nil {
		return Place{}, err
	}
	return s.Place(ctx, p.ID)
}

// UpdatePlace updates an existing place.
func (s *Store) UpdatePlace(ctx context.Context, p Place) (Place, error) {
	p.Title = strings.TrimSpace(p.Title)
	p.Channel = strings.TrimSpace(p.Channel)
	p.Address = strings.TrimSpace(p.Address)
	p.Assistant = strings.TrimSpace(p.Assistant)
	if p.Title == "" || p.Channel == "" || p.Address == "" {
		return Place{}, fmt.Errorf("%w: название, канал и адрес в канале обязательны", ErrBadInput)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Place{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureSpheresTx(ctx, tx, p.Write); err != nil {
		return Place{}, err
	}
	if err := ensureMembersTx(ctx, tx, p.Members); err != nil {
		return Place{}, err
	}
	var assistant any
	if p.Assistant != "" {
		assistant = p.Assistant
	}
	res, err := tx.ExecContext(ctx,
		"UPDATE places SET title = ?, channel = ?, address = ?, assistant = ? WHERE id = ?",
		p.Title, p.Channel, p.Address, assistant, p.ID)
	if err != nil {
		if isConstraintErr(err) {
			return Place{}, fmt.Errorf("%w: адрес (%s, %s) уже занят", ErrConflict, p.Channel, p.Address)
		}
		return Place{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return Place{}, ErrNotFound
	}
	if err := replacePlaceRelationsTx(ctx, tx, p.ID, p.Write, p.Members); err != nil {
		return Place{}, err
	}
	if err := tx.Commit(); err != nil {
		return Place{}, err
	}
	return s.Place(ctx, p.ID)
}

// DeletePlace deletes a place.
func (s *Store) DeletePlace(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM places WHERE id = ?", id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func replacePlaceRelationsTx(ctx context.Context, tx *sql.Tx, placeID string, write, members []string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM place_spheres WHERE place = ?", placeID); err != nil {
		return err
	}
	for _, sp := range normalizeList(write) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO place_spheres (place, sphere) VALUES (?, ?)", placeID, sp); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM place_members WHERE place = ?", placeID); err != nil {
		return err
	}
	for _, mid := range normalizeList(members) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO place_members (place, member) VALUES (?, ?)", placeID, mid); err != nil {
			return err
		}
	}
	return nil
}

// PlacesForInstance returns places where instance is the channel or assistant.
func (s *Store) PlacesForInstance(ctx context.Context, instance string) ([]PlaceView, error) {
	all, err := s.Places(ctx)
	if err != nil {
		return nil, err
	}
	members, err := s.Members(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Member, len(members))
	for _, m := range members {
		byID[m.ID] = m
	}
	out := []PlaceView{}
	for _, p := range all {
		if p.Channel != instance && p.Assistant != instance {
			continue
		}
		mv := make([]PlaceMemberView, 0, len(p.Members))
		for _, mid := range p.Members {
			m, ok := byID[mid]
			if !ok {
				continue
			}
			accs := []string{}
			for _, a := range m.Accounts {
				if a.Channel == p.Channel {
					accs = append(accs, a.Account)
				}
			}
			mv = append(mv, PlaceMemberView{ID: m.ID, Name: m.Name, Accounts: accs})
		}
		out = append(out, PlaceView{
			ID:        p.ID,
			Title:     p.Title,
			Channel:   p.Channel,
			Address:   p.Address,
			Assistant: p.Assistant,
			Read:      p.Read,
			Write:     p.Write,
			Members:   mv,
		})
	}
	return out, nil
}

// --- Service spheres & instances cache ---

// ServiceSpheres returns the operator-selected spheres of a service instance.
func (s *Store) ServiceSpheres(ctx context.Context, instance string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT sphere FROM service_spheres WHERE instance = ? ORDER BY sphere", instance)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var sp string
		if err := rows.Scan(&sp); err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// SetServiceSpheres replaces the operator-selected spheres of a service instance.
func (s *Store) SetServiceSpheres(ctx context.Context, instance string, spheres []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var access string
	err = tx.QueryRowContext(ctx, "SELECT data_access FROM instances_cache WHERE name = ?", instance).Scan(&access)
	if err == nil && access != "service" {
		return fmt.Errorf("%w: экземпляр %q не использует служебный пропуск", ErrBadInput, instance)
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := ensureSpheresTx(ctx, tx, spheres); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM service_spheres WHERE instance = ?", instance); err != nil {
		return err
	}
	for _, sp := range normalizeList(spheres) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO service_spheres (instance, sphere) VALUES (?, ?)", instance, sp); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SyncInstances replaces instances_cache and cleans references to removed instances.
func (s *Store) SyncInstances(ctx context.Context, list []InstanceInfo, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, "DELETE FROM instances_cache"); err != nil {
		return err
	}
	active := make(map[string]bool, len(list))
	for _, inst := range list {
		if inst.NKey != "" {
			if _, err := publicUserKey(inst.NKey); err != nil {
				return fmt.Errorf("%w: некорректный публичный NKey экземпляра", ErrBadInput)
			}
		}
		active[inst.Name] = true
		owner, ch, delivery, run := 0, 0, 0, 0
		if inst.DataOwner {
			owner = 1
		}
		if inst.IsChannel {
			ch = 1
		}
		if inst.IsDelivery {
			delivery = 1
		}
		if inst.Running {
			run = 1
		}
		access := inst.DataAccess
		if access == "" {
			access = "none"
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO instances_cache (name, data_access, data_owner, is_channel, is_delivery, acts, running, updated_at, nkey)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			inst.Name, access, owner, ch, delivery, encodeStringList(normalizeList(inst.Acts)), run, now.Unix(), inst.NKey); err != nil {
			return err
		}
	}

	// Clean up references to removed instances.
	if err := prunePlaceInstancesTx(ctx, tx, active); err != nil {
		return err
	}
	if err := pruneByInstanceTx(ctx, tx, "service_spheres", "instance", active); err != nil {
		return err
	}
	if err := pruneByInstanceTx(ctx, tx, "member_accounts", "channel", active); err != nil {
		return err
	}
	return tx.Commit()
}

func prunePlaceInstancesTx(ctx context.Context, tx *sql.Tx, active map[string]bool) error {
	rows, err := tx.QueryContext(ctx, "SELECT id, channel, COALESCE(assistant, '') FROM places")
	if err != nil {
		return err
	}
	type row struct {
		id, channel, assistant string
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.channel, &r.assistant); err != nil {
			_ = rows.Close()
			return err
		}
		all = append(all, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, r := range all {
		if !active[r.channel] {
			if _, err := tx.ExecContext(ctx, "DELETE FROM places WHERE id = ?", r.id); err != nil {
				return err
			}
			continue
		}
		if r.assistant != "" && !active[r.assistant] {
			if _, err := tx.ExecContext(ctx, "UPDATE places SET assistant = NULL WHERE id = ?", r.id); err != nil {
				return err
			}
		}
	}
	return nil
}

func pruneByInstanceTx(ctx context.Context, tx *sql.Tx, table, col string, active map[string]bool) error {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT DISTINCT %s FROM %s", col, table))
	if err != nil {
		return err
	}
	var stale []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		if !active[name] {
			stale = append(stale, name)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, name := range stale {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE %s = ?", table, col), name); err != nil {
			return err
		}
	}
	return nil
}

// Instances returns all cached module instances.
func (s *Store) Instances(ctx context.Context) ([]InstanceInfo, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT name, data_access, data_owner, is_channel, is_delivery, acts, running, updated_at, nkey FROM instances_cache ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []InstanceInfo{}
	for rows.Next() {
		var in InstanceInfo
		var owner, ch, delivery, run int
		var actsRaw string
		var updated int64
		if err := rows.Scan(&in.Name, &in.DataAccess, &owner, &ch, &delivery, &actsRaw, &run, &updated, &in.NKey); err != nil {
			return nil, err
		}
		in.DataOwner = owner == 1
		in.IsChannel = ch == 1
		in.IsDelivery = delivery == 1
		in.Running = run == 1
		in.Acts = decodeStringList(actsRaw)
		in.UpdatedAt = time.Unix(updated, 0).UTC()
		out = append(out, in)
	}
	return out, rows.Err()
}

// Instance returns one cached instance by name.
func (s *Store) Instance(ctx context.Context, name string) (InstanceInfo, error) {
	var in InstanceInfo
	var owner, ch, delivery, run int
	var actsRaw string
	var updated int64
	err := s.db.QueryRowContext(ctx,
		"SELECT name, data_access, data_owner, is_channel, is_delivery, acts, running, updated_at, nkey FROM instances_cache WHERE name = ?", name,
	).Scan(&in.Name, &in.DataAccess, &owner, &ch, &delivery, &actsRaw, &run, &updated, &in.NKey)
	if errors.Is(err, sql.ErrNoRows) {
		return InstanceInfo{}, ErrNotFound
	}
	if err != nil {
		return InstanceInfo{}, err
	}
	in.DataOwner = owner == 1
	in.IsChannel = ch == 1
	in.IsDelivery = delivery == 1
	in.Running = run == 1
	in.Acts = decodeStringList(actsRaw)
	in.UpdatedAt = time.Unix(updated, 0).UTC()
	return in, nil
}

// OwnersRunning returns names of running data owner instances.
func (s *Store) OwnersRunning(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT name FROM instances_cache WHERE data_owner = 1 AND running = 1 ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// Acts returns the sorted unique list of acts declared by installed instances.
func (s *Store) Acts(ctx context.Context) ([]string, error) {
	insts, err := s.Instances(ctx)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, in := range insts {
		for _, a := range in.Acts {
			set[a] = true
		}
	}
	out := make([]string, 0, len(set))
	for a := range set {
		out = append(out, a)
	}
	sort.Strings(out)
	return out, nil
}

// InstanceUsage returns places referencing instance as channel or assistant.
func (s *Store) InstanceUsage(ctx context.Context, instance string) (InstanceUsage, error) {
	all, err := s.Places(ctx)
	if err != nil {
		return InstanceUsage{}, err
	}
	res := InstanceUsage{
		ChannelPlaces:   []Place{},
		AssistantPlaces: []Place{},
	}
	for _, p := range all {
		if p.Channel == instance {
			res.ChannelPlaces = append(res.ChannelPlaces, p)
		}
		if p.Assistant == instance {
			res.AssistantPlaces = append(res.AssistantPlaces, p)
		}
	}
	return res, nil
}

// --- Pass Log ---

// AddPassLog inserts a pass issuance or denial record.
func (s *Store) AddPassLog(ctx context.Context, e PassLogEntry) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO pass_log (at, kind, source, member, place, result, reason, jti, read, write, acts)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.At.Unix(), e.Kind, e.Source, e.Member, e.Place, e.Result, e.Reason, e.JTI,
		strings.Join(e.Read, ","), strings.Join(e.Write, ","), strings.Join(e.Acts, ","))
	return err
}

// PassLogs returns up to limit log entries newest first, filtered optionally.
func (s *Store) PassLogs(ctx context.Context, source, result string, before int64, limit int) ([]PassLogEntry, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	q := "SELECT id, at, kind, source, member, place, result, reason, jti, read, write, acts FROM pass_log"
	var conds []string
	var args []any
	if source != "" {
		conds = append(conds, "source = ?")
		args = append(args, source)
	}
	if result != "" {
		conds = append(conds, "result = ?")
		args = append(args, result)
	}
	if before > 0 {
		conds = append(conds, "id < ?")
		args = append(args, before)
	}
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []PassLogEntry{}
	for rows.Next() {
		var e PassLogEntry
		var at int64
		var readRaw, writeRaw, actsRaw string
		if err := rows.Scan(&e.ID, &at, &e.Kind, &e.Source, &e.Member, &e.Place, &e.Result, &e.Reason, &e.JTI, &readRaw, &writeRaw, &actsRaw); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0).UTC()
		e.Read = splitCSV(readRaw)
		e.Write = splitCSV(writeRaw)
		e.Acts = splitCSV(actsRaw)
		out = append(out, e)
	}
	return out, rows.Err()
}

// PassCountsSince counts issued and denied pass attempts since the given time.
func (s *Store) PassCountsSince(ctx context.Context, since time.Time) (issued, denied int, err error) {
	rows, err := s.db.QueryContext(ctx, "SELECT result, count(*) FROM pass_log WHERE at >= ? GROUP BY result", since.Unix())
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var res string
		var cnt int
		if err := rows.Scan(&res, &cnt); err != nil {
			return 0, 0, err
		}
		switch res {
		case "issued":
			issued = cnt
		case "denied":
			denied = cnt
		}
	}
	return issued, denied, rows.Err()
}

// PrunePassLog removes pass_log rows older than before.
func (s *Store) PrunePassLog(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM pass_log WHERE at < ?", before.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- Helpers ---

func ensureSpheresTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	for _, id := range ids {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM spheres WHERE id = ?", id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: неизвестная сфера %q", ErrBadInput, id)
		}
	}
	return nil
}

func ensureMembersTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	for _, id := range ids {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM members WHERE id = ?", id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: неизвестный участник %q", ErrBadInput, id)
		}
	}
	return nil
}

func normalizeList(items []string) []string {
	if len(items) == 0 {
		return []string{}
	}
	set := map[string]bool{}
	for _, x := range items {
		x = strings.TrimSpace(x)
		if x != "" {
			set[x] = true
		}
	}
	out := make([]string, 0, len(set))
	for x := range set {
		out = append(out, x)
	}
	sort.Strings(out)
	return out
}

func encodeStringList(items []string) string {
	if items == nil {
		items = []string{}
	}
	b, _ := json.Marshal(items)
	return string(b)
}

func decodeStringList(raw string) []string {
	var out []string
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if out == nil {
		return []string{}
	}
	slices.Sort(out)
	return out
}

func splitCSV(s string) []string {
	if s == "" {
		return []string{}
	}
	return strings.Split(s, ",")
}

func isConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "PRIMARY KEY constraint failed")
}
