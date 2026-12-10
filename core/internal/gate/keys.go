package gate

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"
)

// JWK represents an Ed25519 public key in RFC 8037 / RFC 7517 format.
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	X   string `json:"x"`
	Use string `json:"use"`
	Alg string `json:"alg"`
}

// JWKS is the JSON Web Key Set returned by rpc.gate.v1.keys.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// KeyRecord is a stored signing key pair.
type KeyRecord struct {
	KID        string     `json:"kid"`
	PrivateKey []byte     `json:"-"` // 32-byte Ed25519 seed
	CreatedAt  time.Time  `json:"created_at"`
	RetireAt   *time.Time `json:"retire_at,omitempty"`
}

// GenerateKey creates a new Ed25519 key pair whose kid is its RFC 7638 thumbprint.
func GenerateKey(now time.Time) (KeyRecord, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return KeyRecord{}, fmt.Errorf("gate: generate key: %w", err)
	}
	return KeyRecord{
		KID:        Thumbprint(pub),
		PrivateKey: priv.Seed(),
		CreatedAt:  now.UTC(),
	}, nil
}

// KeyFromSeed constructs a KeyRecord from an existing 32-byte Ed25519 seed.
func KeyFromSeed(seed []byte, now time.Time) (KeyRecord, error) {
	if len(seed) != ed25519.SeedSize {
		return KeyRecord{}, fmt.Errorf("gate: bad seed length %d", len(seed))
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	return KeyRecord{
		KID:        Thumbprint(pub),
		PrivateKey: append([]byte(nil), seed...),
		CreatedAt:  now.UTC(),
	}, nil
}

// Thumbprint computes the RFC 7638 JWK thumbprint of an Ed25519 public key.
// Required OKP members in lexicographical order: crv, kty, x.
func Thumbprint(pub ed25519.PublicKey) string {
	x := base64.RawURLEncoding.EncodeToString(pub)
	canonical, _ := json.Marshal(struct {
		Crv string `json:"crv"`
		Kty string `json:"kty"`
		X   string `json:"x"`
	}{
		Crv: "Ed25519",
		Kty: "OKP",
		X:   x,
	})
	sum := sha256.Sum256(canonical)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// PublicJWK returns the public JWK of this key record.
func (k KeyRecord) PublicJWK() (JWK, error) {
	if len(k.PrivateKey) != ed25519.SeedSize {
		return JWK{}, fmt.Errorf("gate: bad seed for key %s", k.KID)
	}
	priv := ed25519.NewKeyFromSeed(k.PrivateKey)
	pub := priv.Public().(ed25519.PublicKey)
	return JWK{
		Kty: "OKP",
		Crv: "Ed25519",
		Kid: k.KID,
		X:   base64.RawURLEncoding.EncodeToString(pub),
		Use: "sig",
		Alg: "EdDSA",
	}, nil
}
