// Package auth implements sign-in to the core: the one-time owner code,
// password hashes, sessions, the snapshot key and brute-force limits.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Params are argon2id parameters. Memory is in KiB.
type Params struct {
	Memory  uint32
	Time    uint32
	Threads uint8
}

var (
	// PasswordParams follow the second recommended option of RFC 9106.
	PasswordParams = Params{Memory: 64 * 1024, Time: 3, Threads: 4}
	// SnapshotParams are heavier: the snapshot key is derived twice in the
	// life of an installation, at registration and at restore.
	SnapshotParams = Params{Memory: 256 * 1024, Time: 3, Threads: 4}
)

const (
	saltLen = 16
	keyLen  = 32
)

var b64 = base64.RawStdEncoding

// encodePHC writes argon2id parameters, salt and an optional hash as a PHC
// string: $argon2id$v=19$m=65536,t=3,p=4$<salt>[$<hash>].
func encodePHC(p Params, salt, hash []byte) string {
	s := fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s", argon2.Version, p.Memory, p.Time, p.Threads, b64.EncodeToString(salt))
	if hash != nil {
		s += "$" + b64.EncodeToString(hash)
	}
	return s
}

// decodePHC parses a PHC string; hash is nil when the string has none.
func decodePHC(s string) (p Params, salt, hash []byte, err error) {
	parts := strings.Split(s, "$")
	if len(parts) != 5 && len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return Params{}, nil, nil, errors.New("auth: not an argon2id PHC string")
	}
	var v int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &v); err != nil || v != argon2.Version {
		return Params{}, nil, nil, errors.New("auth: unsupported argon2 version")
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.Memory, &p.Time, &p.Threads); err != nil {
		return Params{}, nil, nil, fmt.Errorf("auth: bad argon2 parameters: %w", err)
	}
	if p.Memory == 0 || p.Time == 0 || p.Threads == 0 {
		return Params{}, nil, nil, errors.New("auth: bad argon2 parameters")
	}
	if salt, err = b64.DecodeString(parts[4]); err != nil {
		return Params{}, nil, nil, fmt.Errorf("auth: bad salt: %w", err)
	}
	if len(parts) == 6 {
		if hash, err = b64.DecodeString(parts[5]); err != nil {
			return Params{}, nil, nil, fmt.Errorf("auth: bad hash: %w", err)
		}
	}
	return p, salt, hash, nil
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return b
}

// Hasher computes argon2id hashes and caps how many run at once, so sign-in
// cannot exhaust memory on a small server.
type Hasher struct {
	params Params
	slots  chan struct{}
}

// NewHasher returns a hasher with the given parameters that runs at most
// concurrent computations at a time.
func NewHasher(params Params, concurrent int) *Hasher {
	return &Hasher{params: params, slots: make(chan struct{}, concurrent)}
}

func (h *Hasher) acquire(ctx context.Context) error {
	select {
	case h.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Hasher) release() { <-h.slots }

// Hash returns a PHC string for password with a fresh salt.
func (h *Hasher) Hash(ctx context.Context, password string) (string, error) {
	if err := h.acquire(ctx); err != nil {
		return "", err
	}
	defer h.release()
	salt := randomBytes(saltLen)
	key := argon2.IDKey([]byte(password), salt, h.params.Time, h.params.Memory, h.params.Threads, keyLen)
	return encodePHC(h.params, salt, key), nil
}

// Verify reports whether password matches the PHC string, using the
// parameters stored in it.
func (h *Hasher) Verify(ctx context.Context, phc, password string) (bool, error) {
	p, salt, want, err := decodePHC(phc)
	if err != nil {
		return false, err
	}
	if want == nil {
		return false, errors.New("auth: PHC string has no hash")
	}
	if err := h.acquire(ctx); err != nil {
		return false, err
	}
	defer h.release()
	got := argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}
