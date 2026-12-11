package auth

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/poznik/alterme/core/internal/store"
)

// Cheap parameters keep the tests fast; the format is the same.
var testParams = Params{Memory: 1024, Time: 1, Threads: 1}

const (
	alicePassword    = "correct horse battery staple"
	aliceSnapshotPwd = "another long passphrase here"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fixture struct {
	svc   *Service
	st    *store.Store
	path  string
	clock *clock
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "core.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := &clock{now: time.Unix(1_765_000_000, 0).UTC()}
	svc := NewService(st, Config{PasswordParams: testParams, SnapshotParams: testParams, Now: c.Now})
	return &fixture{svc: svc, st: st, path: path, clock: c}
}

func (f *fixture) register(t *testing.T) (Account, string) {
	t.Helper()
	ctx := context.Background()
	code, err := f.svc.IssueSetupCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	acc, token, err := f.svc.Setup(ctx, SetupRequest{
		Code: code, Login: "alice", Password: alicePassword, SnapshotPassword: aliceSnapshotPwd,
	})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	return acc, token
}

func TestSetupCodeFormat(t *testing.T) {
	display, hash := NewSetupCode()
	if len(display) != 19 || strings.Count(display, "-") != 3 {
		t.Fatalf("display = %q", display)
	}
	norm, ok := NormalizeSetupCode(strings.ToLower(strings.ReplaceAll(display, "-", " ")))
	if !ok || !bytes.Equal(HashSetupCode(norm), hash) {
		t.Fatalf("normalize(%q) = %q, %v", display, norm, ok)
	}
	if got, ok := NormalizeSetupCode("oooo-iiii-llll-0000"); !ok || got != "0000111111110000" {
		t.Fatalf("lookalikes = %q, %v", got, ok)
	}
	for _, bad := range []string{"", "ABCD", "ABCD-EFGH-JKMN-PQRSU", "ABCD-EFGH-JKMN-PQR!"} {
		if _, ok := NormalizeSetupCode(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPasswordHash(t *testing.T) {
	ctx := context.Background()
	h := NewHasher(testParams, 1)
	phc, err := h.Hash(ctx, alicePassword)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(phc, "$argon2id$v=19$m=1024,t=1,p=1$") {
		t.Fatalf("phc = %q", phc)
	}
	if ok, err := h.Verify(ctx, phc, alicePassword); !ok || err != nil {
		t.Fatalf("verify right = %v, %v", ok, err)
	}
	if ok, _ := h.Verify(ctx, phc, "wrong password!"); ok {
		t.Fatal("wrong password verified")
	}
	if _, err := h.Verify(ctx, "$bcrypt$x", alicePassword); err == nil {
		t.Fatal("foreign hash accepted")
	}
}

func TestDefaultParams(t *testing.T) {
	if PasswordParams != (Params{Memory: 65536, Time: 3, Threads: 4}) {
		t.Fatalf("password params = %+v", PasswordParams)
	}
	if SnapshotParams != (Params{Memory: 262144, Time: 3, Threads: 4}) {
		t.Fatalf("snapshot params = %+v", SnapshotParams)
	}
}

func TestSetupNeedsTheCode(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	req := SetupRequest{Login: "alice", Password: alicePassword, SnapshotPassword: aliceSnapshotPwd}

	if _, _, err := f.svc.Setup(ctx, req); !errors.Is(err, ErrBadCode) {
		t.Fatalf("no code: err = %v", err)
	}
	if _, err := f.svc.IssueSetupCode(ctx); err != nil {
		t.Fatal(err)
	}
	req.Code = "AAAA-AAAA-AAAA-AAAA"
	if _, _, err := f.svc.Setup(ctx, req); !errors.Is(err, ErrBadCode) {
		t.Fatalf("wrong code: err = %v", err)
	}
	if owner, _ := f.svc.HasOwner(ctx); owner {
		t.Fatal("owner created without the code")
	}
}

func TestSetupOnce(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	code, err := f.svc.IssueSetupCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := SetupRequest{Code: code, Login: " Alice ", Password: alicePassword, SnapshotPassword: aliceSnapshotPwd}
	acc, token, err := f.svc.Setup(ctx, req)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	if acc.Login != "alice" || acc.Role != store.RoleOwner || token == "" {
		t.Fatalf("account = %+v, token = %q", acc, token)
	}
	if _, _, err := f.svc.Setup(ctx, req); !errors.Is(err, ErrOwnerExists) {
		t.Fatalf("second setup: err = %v", err)
	}
	if _, err := f.svc.IssueSetupCode(ctx); !errors.Is(err, ErrOwnerExists) {
		t.Fatalf("code after owner: err = %v", err)
	}
}

func TestSetupRace(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	code, err := f.svc.IssueSetupCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const n = 4
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, _, errs[i] = f.svc.Setup(ctx, SetupRequest{
				Code: code, Login: "alice", Password: alicePassword, SnapshotPassword: aliceSnapshotPwd,
			})
		})
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrOwnerExists), errors.Is(err, ErrBadCode):
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d registrations succeeded, want 1", ok)
	}
}

func TestNewCodeReplacesOld(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	old, _ := f.svc.IssueSetupCode(ctx)
	fresh, _ := f.svc.IssueSetupCode(ctx)
	req := SetupRequest{Code: old, Login: "alice", Password: alicePassword, SnapshotPassword: aliceSnapshotPwd}
	if _, _, err := f.svc.Setup(ctx, req); !errors.Is(err, ErrBadCode) {
		t.Fatalf("old code: err = %v", err)
	}
	req.Code = fresh
	if _, _, err := f.svc.Setup(ctx, req); err != nil {
		t.Fatalf("fresh code: %v", err)
	}
}

func TestSetupValidation(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	code, _ := f.svc.IssueSetupCode(ctx)
	cases := map[string]SetupRequest{
		"bad_login":                   {Login: "Алиса", Password: alicePassword, SnapshotPassword: aliceSnapshotPwd},
		"password_too_short":          {Login: "alice", Password: "short", SnapshotPassword: aliceSnapshotPwd},
		"snapshot_password_too_short": {Login: "alice", Password: alicePassword, SnapshotPassword: "short"},
		"password_too_long":           {Login: "alice", Password: strings.Repeat("a", 257), SnapshotPassword: aliceSnapshotPwd},
		"same_passwords":              {Login: "alice", Password: alicePassword, SnapshotPassword: alicePassword},
	}
	for want, req := range cases {
		req.Code = code
		_, _, err := f.svc.Setup(ctx, req)
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Code != want {
			t.Errorf("%s: err = %v", want, err)
		}
	}
	if owner, _ := f.svc.HasOwner(ctx); owner {
		t.Fatal("owner created from invalid input")
	}
}

func TestSnapshotKeyKeepsNoSecret(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.register(t)

	key, err := f.st.SnapshotKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sk := SnapshotKey{PublicKey: key.PublicKey, KDF: key.KDF}
	h := NewHasher(testParams, 1)
	if ok, err := CheckSnapshotPassword(ctx, h, sk, aliceSnapshotPwd); !ok || err != nil {
		t.Fatalf("right snapshot password = %v, %v", ok, err)
	}
	if ok, _ := CheckSnapshotPassword(ctx, h, sk, alicePassword); ok {
		t.Fatal("login password opened the snapshot key")
	}
	priv, err := SnapshotPrivateKey(ctx, h, key.KDF, aliceSnapshotPwd)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(priv.PublicKey().Bytes(), key.PublicKey) {
		t.Fatal("private key does not match the stored public key")
	}

	// Nothing in the database file holds a password or the private key.
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	secrets := [][]byte{[]byte(alicePassword), []byte(aliceSnapshotPwd), priv.Bytes()}
	for _, table := range []string{"accounts", "sessions", "setup_code", "snapshot_key"} {
		for _, v := range dumpTable(t, db, table) {
			for _, s := range secrets {
				if bytes.Contains(v, s) {
					t.Fatalf("table %s holds a secret", table)
				}
			}
		}
	}
}

func dumpTable(t *testing.T, db *sql.DB, table string) [][]byte {
	t.Helper()
	rows, err := db.Query("SELECT * FROM " + table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols, _ := rows.Columns()
	var out [][]byte
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for _, v := range vals {
			switch v := v.(type) {
			case []byte:
				out = append(out, v)
			case string:
				out = append(out, []byte(v))
			}
		}
	}
	return out
}

func TestLogin(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.register(t)

	if _, _, err := f.svc.Login(ctx, "alice", "wrong password!", ""); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("wrong password: err = %v", err)
	}
	if _, _, err := f.svc.Login(ctx, "bob", alicePassword, ""); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("unknown login: err = %v", err)
	}
	acc, token, err := f.svc.Login(ctx, "ALICE", alicePassword, "test")
	if err != nil || acc.Login != "alice" || token == "" {
		t.Fatalf("login = %+v, %q, %v", acc, token, err)
	}
	if got, err := f.svc.Authenticate(ctx, token); err != nil || got.Login != "alice" {
		t.Fatalf("authenticate = %+v, %v", got, err)
	}
}

func TestSessionExpiry(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	_, token := f.register(t)

	// Activity keeps the session alive past the idle timeout...
	for range 11 {
		f.clock.Add(8 * 24 * time.Hour)
		if _, err := f.svc.Authenticate(ctx, token); err != nil {
			t.Fatalf("active session dropped: %v", err)
		}
	}
	// ...but not past the absolute limit of 90 days.
	f.clock.Add(8 * 24 * time.Hour)
	if _, err := f.svc.Authenticate(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Fatalf("after 90 days: err = %v", err)
	}

	_, token2, err := f.svc.Login(ctx, "alice", alicePassword, "")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(14 * 24 * time.Hour)
	if _, err := f.svc.Authenticate(ctx, token2); !errors.Is(err, ErrNoSession) {
		t.Fatalf("after 14 idle days: err = %v", err)
	}
	if _, err := f.svc.Authenticate(ctx, ""); !errors.Is(err, ErrNoSession) {
		t.Fatalf("empty token: err = %v", err)
	}
}

func TestLogoutAndPasswordChange(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	acc, first := f.register(t)
	_, second, _ := f.svc.Login(ctx, "alice", alicePassword, "")
	_, third, _ := f.svc.Login(ctx, "alice", alicePassword, "")

	if err := f.svc.Logout(ctx, third); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Authenticate(ctx, third); !errors.Is(err, ErrNoSession) {
		t.Fatalf("after logout: %v", err)
	}

	const next = "a brand new passphrase"
	if err := f.svc.ChangePassword(ctx, first, acc, "wrong password!", next); !errors.Is(err, ErrBadPassword) {
		t.Fatalf("wrong current: err = %v", err)
	}
	if err := f.svc.ChangePassword(ctx, first, acc, alicePassword, "short"); err == nil {
		t.Fatal("short new password accepted")
	}
	if err := f.svc.ChangePassword(ctx, first, acc, alicePassword, next); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Authenticate(ctx, first); err != nil {
		t.Fatalf("current session ended by password change: %v", err)
	}
	if _, err := f.svc.Authenticate(ctx, second); !errors.Is(err, ErrNoSession) {
		t.Fatalf("other session survived password change: %v", err)
	}
	if _, _, err := f.svc.Login(ctx, "alice", next, ""); err != nil {
		t.Fatalf("login with new password: %v", err)
	}

	if err := f.svc.LogoutAll(ctx, acc); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Authenticate(ctx, first); !errors.Is(err, ErrNoSession) {
		t.Fatalf("after logout everywhere: %v", err)
	}
}

func TestChangeSnapshotPassword(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	acc, _ := f.register(t)

	if err := f.svc.ChangeSnapshotPassword(ctx, acc, "wrong password!", "brand new snapshot pass"); !errors.Is(err, ErrBadPassword) {
		t.Fatalf("wrong login password = %v", err)
	}
	var ve *ValidationError
	if err := f.svc.ChangeSnapshotPassword(ctx, acc, alicePassword, "short"); !errors.As(err, &ve) || ve.Code != "snapshot_password_too_short" {
		t.Fatalf("short snapshot password = %v", err)
	}
	if err := f.svc.ChangeSnapshotPassword(ctx, acc, alicePassword, alicePassword); !errors.As(err, &ve) || ve.Code != "same_passwords" {
		t.Fatalf("same passwords = %v", err)
	}
	const nextSnap = "brand new snapshot passphrase"
	if err := f.svc.ChangeSnapshotPassword(ctx, acc, alicePassword, nextSnap); err != nil {
		t.Fatalf("change snapshot password: %v", err)
	}
	key, err := f.st.SnapshotKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHasher(testParams, 1)
	if ok, err := CheckSnapshotPassword(ctx, h, SnapshotKey{PublicKey: key.PublicKey, KDF: key.KDF}, nextSnap); !ok || err != nil {
		t.Fatalf("new snapshot password failed: %v, %v", ok, err)
	}
	if ok, _ := CheckSnapshotPassword(ctx, h, SnapshotKey{PublicKey: key.PublicKey, KDF: key.KDF}, aliceSnapshotPwd); ok {
		t.Fatal("old snapshot password still matches")
	}
}

func TestPruneSessions(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.register(t)
	f.clock.Add(15 * 24 * time.Hour)
	n, err := f.svc.PruneSessions(ctx)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
}

func TestLimiter(t *testing.T) {
	c := &clock{now: time.Unix(1_765_000_000, 0)}
	l := NewLimiter(c.Now)
	const a, b = "192.0.2.1", "192.0.2.2"

	for range 4 {
		l.Fail(a)
	}
	if w := l.Wait(a); w != 0 {
		t.Fatalf("after 4 failures wait = %v", w)
	}
	l.Fail(a)
	if w := l.Wait(a); w != time.Second {
		t.Fatalf("after 5 failures wait = %v, want 1s", w)
	}
	if w := l.Wait(b); w != 0 {
		t.Fatalf("other client waits %v", w)
	}
	for range 10 {
		l.Fail(a)
	}
	if w := l.Wait(a); w != time.Minute {
		t.Fatalf("pause = %v, want the 1m cap", w)
	}
	l.Succeed(a)
	if w := l.Wait(a); w != 0 {
		t.Fatalf("after success wait = %v", w)
	}

	// The core-wide ceiling: 30 failures within a minute stop everyone.
	g := NewLimiter(c.Now)
	for i := range 30 {
		g.Fail("198.51.100." + string(rune('a'+i%26)))
	}
	if w := g.Wait("203.0.113.9"); w <= 0 {
		t.Fatal("global ceiling not applied")
	}
	c.Add(time.Minute)
	if w := g.Wait("203.0.113.9"); w != 0 {
		t.Fatalf("ceiling outlived its window: %v", w)
	}
}
