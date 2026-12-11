package auth

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/poznik/alterme/core/internal/store"
)

// Errors a caller maps to answers.
var (
	ErrOwnerExists    = errors.New("auth: owner already registered")
	ErrBadCode        = errors.New("auth: wrong setup code")
	ErrBadCredentials = errors.New("auth: wrong login or password")
	ErrBadPassword    = errors.New("auth: wrong current password")
	ErrNoSession      = errors.New("auth: no valid session")
)

// ValidationError explains why input was rejected. Code is stable for
// clients; Message is for people.
type ValidationError struct {
	Code    string
	Message string
}

func (e *ValidationError) Error() string { return "auth: " + e.Code }

// Input limits.
const (
	MinPasswordLen = 12
	MaxPasswordLen = 256
)

var loginRe = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)

// Config tunes a Service. Zero values mean the defaults of the design.
type Config struct {
	PasswordParams Params
	SnapshotParams Params
	IdleTimeout    time.Duration // default 14 days
	MaxAge         time.Duration // default 90 days
	TouchEvery     time.Duration // default 1 minute
	Now            func() time.Time
}

// Service signs people in to the core.
type Service struct {
	st       *store.Store
	pw       *Hasher
	snap     *Hasher
	idle     time.Duration
	maxAge   time.Duration
	touch    time.Duration
	now      func() time.Time
	dummyMu  sync.Mutex
	dummyPHC string
}

// NewService returns a Service over st.
func NewService(st *store.Store, cfg Config) *Service {
	if cfg.PasswordParams == (Params{}) {
		cfg.PasswordParams = PasswordParams
	}
	if cfg.SnapshotParams == (Params{}) {
		cfg.SnapshotParams = SnapshotParams
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = 14 * 24 * time.Hour
	}
	if cfg.MaxAge == 0 {
		cfg.MaxAge = 90 * 24 * time.Hour
	}
	if cfg.TouchEvery == 0 {
		cfg.TouchEvery = time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{
		st:     st,
		pw:     NewHasher(cfg.PasswordParams, 2),
		snap:   NewHasher(cfg.SnapshotParams, 1),
		idle:   cfg.IdleTimeout,
		maxAge: cfg.MaxAge,
		touch:  cfg.TouchEvery,
		now:    cfg.Now,
	}
}

// MaxAge is how long a session lives at most; the cookie uses it.
func (s *Service) MaxAge() time.Duration { return s.maxAge }

// HasOwner reports whether the owner has registered.
func (s *Service) HasOwner(ctx context.Context) (bool, error) { return s.st.HasOwner(ctx) }

// IssueSetupCode makes a new one-time code; the previous one stops working.
// It fails with ErrOwnerExists once the owner has registered.
func (s *Service) IssueSetupCode(ctx context.Context) (string, error) {
	display, hash := NewSetupCode()
	if err := s.st.ReplaceSetupCode(ctx, hash, s.now()); err != nil {
		if errors.Is(err, store.ErrOwnerExists) {
			return "", ErrOwnerExists
		}
		return "", err
	}
	return display, nil
}

// SetupRequest is the owner registration form.
type SetupRequest struct {
	Code             string
	Login            string
	Password         string
	SnapshotPassword string
	UserAgent        string
}

// Account is the signed-in person as clients see it.
type Account struct {
	ID    int64  `json:"-"`
	Login string `json:"login"`
	Role  string `json:"role"`
}

func publicAccount(a store.Account) Account {
	return Account{ID: a.ID, Login: a.Login, Role: a.Role}
}

// NormalizeLogin lowercases and trims a login.
func NormalizeLogin(login string) string { return strings.ToLower(strings.TrimSpace(login)) }

func checkPassword(field, pw string) error {
	n := utf8.RuneCountInString(pw)
	if n < MinPasswordLen {
		return &ValidationError{Code: field + "_too_short", Message: "Пароль короче 12 символов."}
	}
	if n > MaxPasswordLen {
		return &ValidationError{Code: field + "_too_long", Message: "Пароль длиннее 256 символов."}
	}
	return nil
}

// Setup registers the owner and opens their first session. The code is
// checked before the slow hashing and again inside the transaction.
func (s *Service) Setup(ctx context.Context, req SetupRequest) (Account, string, error) {
	if owner, err := s.st.HasOwner(ctx); err != nil {
		return Account{}, "", err
	} else if owner {
		return Account{}, "", ErrOwnerExists
	}
	code, ok := NormalizeSetupCode(req.Code)
	if !ok {
		return Account{}, "", ErrBadCode
	}
	codeHash := HashSetupCode(code)
	if match, err := s.st.CheckSetupCode(ctx, codeHash); err != nil {
		return Account{}, "", err
	} else if !match {
		return Account{}, "", ErrBadCode
	}

	login := NormalizeLogin(req.Login)
	if !loginRe.MatchString(login) {
		return Account{}, "", &ValidationError{Code: "bad_login", Message: "Логин — от 1 до 64 знаков: латинские буквы, цифры, точка, дефис, подчёркивание."}
	}
	if err := checkPassword("password", req.Password); err != nil {
		return Account{}, "", err
	}
	if err := checkPassword("snapshot_password", req.SnapshotPassword); err != nil {
		return Account{}, "", err
	}
	if req.Password == req.SnapshotPassword {
		return Account{}, "", &ValidationError{Code: "same_passwords", Message: "Пароль снимков должен отличаться от пароля входа."}
	}

	phc, err := s.pw.Hash(ctx, req.Password)
	if err != nil {
		return Account{}, "", err
	}
	key, err := NewSnapshotKey(ctx, s.snap, req.SnapshotPassword)
	if err != nil {
		return Account{}, "", err
	}

	now := s.now()
	token, tokenHash := NewSessionToken()
	acc, err := s.st.RegisterOwner(ctx, codeHash,
		store.Account{Login: login, PasswordHash: phc, CreatedAt: now, PasswordAt: now},
		store.SnapshotKey{PublicKey: key.PublicKey, KDF: key.KDF, CreatedAt: now},
		store.Session{TokenHash: tokenHash, CreatedAt: now, SeenAt: now, UserAgent: clip(req.UserAgent)})
	switch {
	case errors.Is(err, store.ErrOwnerExists):
		return Account{}, "", ErrOwnerExists
	case errors.Is(err, store.ErrBadCode):
		return Account{}, "", ErrBadCode
	case err != nil:
		return Account{}, "", err
	}
	return publicAccount(acc), token, nil
}

// Login checks the password and opens a session. An unknown login still costs
// a hash, so timing does not tell which logins exist.
func (s *Service) Login(ctx context.Context, login, password, userAgent string) (Account, string, error) {
	acc, err := s.st.AccountByLogin(ctx, NormalizeLogin(login))
	if errors.Is(err, store.ErrNotFound) {
		dummy, derr := s.dummy(ctx)
		if derr != nil {
			return Account{}, "", derr
		}
		if _, err := s.pw.Verify(ctx, dummy, password); err != nil {
			return Account{}, "", err
		}
		return Account{}, "", ErrBadCredentials
	}
	if err != nil {
		return Account{}, "", err
	}
	ok, err := s.pw.Verify(ctx, acc.PasswordHash, password)
	if err != nil {
		return Account{}, "", err
	}
	if !ok {
		return Account{}, "", ErrBadCredentials
	}
	now := s.now()
	token, hash := NewSessionToken()
	if err := s.st.CreateSession(ctx, store.Session{
		TokenHash: hash, AccountID: acc.ID, CreatedAt: now, SeenAt: now, UserAgent: clip(userAgent),
	}); err != nil {
		return Account{}, "", err
	}
	return publicAccount(acc), token, nil
}

func (s *Service) dummy(ctx context.Context) (string, error) {
	s.dummyMu.Lock()
	defer s.dummyMu.Unlock()
	if s.dummyPHC == "" {
		phc, err := s.pw.Hash(ctx, "no such account")
		if err != nil {
			return "", err
		}
		s.dummyPHC = phc
	}
	return s.dummyPHC, nil
}

// Authenticate resolves a session token. Expired sessions are deleted.
func (s *Service) Authenticate(ctx context.Context, token string) (Account, error) {
	if token == "" {
		return Account{}, ErrNoSession
	}
	hash := HashSessionToken(token)
	sess, acc, err := s.st.SessionAccount(ctx, hash)
	if errors.Is(err, store.ErrNotFound) {
		return Account{}, ErrNoSession
	}
	if err != nil {
		return Account{}, err
	}
	now := s.now()
	if now.Sub(sess.SeenAt) >= s.idle || now.Sub(sess.CreatedAt) >= s.maxAge {
		if err := s.st.DeleteSession(ctx, hash); err != nil {
			return Account{}, err
		}
		return Account{}, ErrNoSession
	}
	if now.Sub(sess.SeenAt) >= s.touch {
		if err := s.st.TouchSession(ctx, hash, now); err != nil {
			return Account{}, err
		}
	}
	return publicAccount(acc), nil
}

// Logout ends the session of token.
func (s *Service) Logout(ctx context.Context, token string) error {
	return s.st.DeleteSession(ctx, HashSessionToken(token))
}

// LogoutAll ends every session of the account, the current one included.
func (s *Service) LogoutAll(ctx context.Context, acc Account) error {
	return s.st.DeleteAccountSessions(ctx, acc.ID, nil)
}

// ChangePassword sets a new password after checking the current one and ends
// every other session of the account.
func (s *Service) ChangePassword(ctx context.Context, token string, acc Account, current, next string) error {
	stored, err := s.st.AccountByLogin(ctx, acc.Login)
	if err != nil {
		return err
	}
	ok, err := s.pw.Verify(ctx, stored.PasswordHash, current)
	if err != nil {
		return err
	}
	if !ok {
		return ErrBadPassword
	}
	if err := checkPassword("password", next); err != nil {
		return err
	}
	phc, err := s.pw.Hash(ctx, next)
	if err != nil {
		return err
	}
	return s.st.UpdatePassword(ctx, acc.ID, phc, s.now(), HashSessionToken(token))
}

// ChangeSnapshotPassword derives and stores a new X25519 snapshot public key
// after checking the owner's current login password.
func (s *Service) ChangeSnapshotPassword(ctx context.Context, acc Account, currentLoginPassword, newSnapshotPassword string) error {
	stored, err := s.st.AccountByLogin(ctx, acc.Login)
	if err != nil {
		return err
	}
	ok, err := s.pw.Verify(ctx, stored.PasswordHash, currentLoginPassword)
	if err != nil {
		return err
	}
	if !ok {
		return ErrBadPassword
	}
	if err := checkPassword("snapshot_password", newSnapshotPassword); err != nil {
		return err
	}
	if newSnapshotPassword == currentLoginPassword {
		return &ValidationError{Code: "same_passwords", Message: "Пароль снимков должен отличаться от пароля входа."}
	}
	key, err := NewSnapshotKey(ctx, s.snap, newSnapshotPassword)
	if err != nil {
		return err
	}
	return s.st.UpdateSnapshotKey(ctx, store.SnapshotKey{
		PublicKey: key.PublicKey,
		KDF:       key.KDF,
		CreatedAt: s.now(),
	})
}

// PruneSessions deletes expired sessions.
func (s *Service) PruneSessions(ctx context.Context) (int64, error) {
	now := s.now()
	return s.st.DeleteExpiredSessions(ctx, now.Add(-s.idle), now.Add(-s.maxAge))
}

func clip(ua string) string {
	const limit = 256
	if len(ua) <= limit {
		return ua
	}
	ua = ua[:limit]
	for !utf8.ValidString(ua) {
		ua = ua[:len(ua)-1]
	}
	return ua
}
