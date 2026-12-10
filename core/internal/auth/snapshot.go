package auth

import (
	"context"
	"crypto/ecdh"
	"crypto/subtle"
	"fmt"

	"golang.org/x/crypto/argon2"
)

// SnapshotKey is what the core keeps about the snapshot password: the X25519
// public key derived from it and the PHC string with the derivation
// parameters and salt. Neither the password nor the private key is kept.
type SnapshotKey struct {
	PublicKey []byte
	KDF       string
}

// NewSnapshotKey derives a key pair from password with a fresh salt and
// returns its public half.
func NewSnapshotKey(ctx context.Context, h *Hasher, password string) (SnapshotKey, error) {
	salt := randomBytes(saltLen)
	pub, err := deriveSnapshotPublic(ctx, h, h.params, salt, password)
	if err != nil {
		return SnapshotKey{}, err
	}
	return SnapshotKey{PublicKey: pub, KDF: encodePHC(h.params, salt, nil)}, nil
}

// CheckSnapshotPassword reports whether password derives the stored public
// key. A restore uses the same check to tell a wrong password at once.
func CheckSnapshotPassword(ctx context.Context, h *Hasher, key SnapshotKey, password string) (bool, error) {
	p, salt, _, err := decodePHC(key.KDF)
	if err != nil {
		return false, err
	}
	pub, err := deriveSnapshotPublic(ctx, h, p, salt, password)
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(pub, key.PublicKey) == 1, nil
}

// SnapshotPrivateKey derives the X25519 private key from the password. Only
// a restore needs it; the running core never calls it.
func SnapshotPrivateKey(ctx context.Context, h *Hasher, kdf, password string) (*ecdh.PrivateKey, error) {
	p, salt, _, err := decodePHC(kdf)
	if err != nil {
		return nil, err
	}
	return deriveSnapshotPrivate(ctx, h, p, salt, password)
}

func deriveSnapshotPrivate(ctx context.Context, h *Hasher, p Params, salt []byte, password string) (*ecdh.PrivateKey, error) {
	if err := h.acquire(ctx); err != nil {
		return nil, err
	}
	defer h.release()
	k := argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, keyLen)
	priv, err := ecdh.X25519().NewPrivateKey(k)
	if err != nil {
		return nil, fmt.Errorf("auth: snapshot key: %w", err)
	}
	return priv, nil
}

func deriveSnapshotPublic(ctx context.Context, h *Hasher, p Params, salt []byte, password string) ([]byte, error) {
	priv, err := deriveSnapshotPrivate(ctx, h, p, salt, password)
	if err != nil {
		return nil, err
	}
	return priv.PublicKey().Bytes(), nil
}
