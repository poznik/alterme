// Package snapshot creates and restores encrypted full-installation backups.
package snapshot

import (
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"filippo.io/age"
)

const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// KeyFingerprint returns the hex SHA-256 of an X25519 public key.
func KeyFingerprint(pub []byte) string {
	if len(pub) == 0 {
		return ""
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

// RecipientFromPublicKey converts a 32-byte X25519 public key to an age recipient.
func RecipientFromPublicKey(pub []byte) (*age.X25519Recipient, string, error) {
	if len(pub) != 32 {
		return nil, "", fmt.Errorf("snapshot: expected 32-byte public key, got %d", len(pub))
	}
	s, err := encodeBech32("age", pub)
	if err != nil {
		return nil, "", err
	}
	//lint:ignore SA1019 SnapshotKey derives deterministic 32-byte X25519 keys from Argon2id.
	r, err := age.ParseX25519Recipient(s)
	if err != nil {
		return nil, "", fmt.Errorf("snapshot: parse age recipient: %w", err)
	}
	return r, s, nil
}

// IdentityFromPrivateKey converts an X25519 private key to an age identity.
func IdentityFromPrivateKey(priv *ecdh.PrivateKey) (*age.X25519Identity, error) {
	if priv == nil {
		return nil, errors.New("snapshot: nil private key")
	}
	raw := priv.Bytes()
	if len(raw) != 32 {
		return nil, fmt.Errorf("snapshot: expected 32-byte private key, got %d", len(raw))
	}
	s, err := encodeBech32("age-secret-key-", raw)
	if err != nil {
		return nil, err
	}
	id, err := age.ParseX25519Identity(strings.ToUpper(s))
	if err != nil {
		return nil, fmt.Errorf("snapshot: parse age identity: %w", err)
	}
	return id, nil
}

// Encrypt wraps dst in an age stream encrypted to the X25519 public key.
func Encrypt(pub []byte, dst io.Writer) (io.WriteCloser, error) {
	r, _, err := RecipientFromPublicKey(pub)
	if err != nil {
		return nil, err
	}
	return age.Encrypt(dst, r)
}

// Decrypt unwraps src using the X25519 private key.
func Decrypt(priv *ecdh.PrivateKey, src io.Reader) (io.Reader, error) {
	id, err := IdentityFromPrivateKey(priv)
	if err != nil {
		return nil, err
	}
	return age.Decrypt(src, id)
}

func encodeBech32(hrp string, data []byte) (string, error) {
	conv, err := convertBits(data, 8, 5, true)
	if err != nil {
		return "", err
	}
	combined := append(conv, bech32Checksum(hrp, conv)...)
	var b strings.Builder
	b.Grow(len(hrp) + 1 + len(combined))
	b.WriteString(hrp)
	b.WriteByte('1')
	for _, p := range combined {
		b.WriteByte(bech32Charset[p])
	}
	return b.String(), nil
}

func convertBits(data []byte, fromBits, toBits uint, pad bool) ([]byte, error) {
	acc := uint(0)
	bits := uint(0)
	maxv := uint((1 << toBits) - 1)
	var ret []byte
	for _, value := range data {
		acc = (acc << fromBits) | uint(value)
		bits += fromBits
		for bits >= toBits {
			bits -= toBits
			ret = append(ret, byte((acc>>bits)&maxv))
		}
	}
	if pad {
		if bits > 0 {
			ret = append(ret, byte((acc<<(toBits-bits))&maxv))
		}
	} else if bits >= fromBits || ((acc<<(toBits-bits))&maxv) != 0 {
		return nil, errors.New("snapshot: invalid bech32 padding")
	}
	return ret, nil
}

func bech32Polymod(values []byte) uint32 {
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i := range 5 {
			if (top>>i)&1 != 0 {
				chk ^= gen[i]
			}
		}
	}
	return chk
}

func bech32HRPExpand(hrp string) []byte {
	ret := make([]byte, len(hrp)*2+1)
	for i := range len(hrp) {
		c := hrp[i]
		ret[i] = c >> 5
		ret[i+len(hrp)+1] = c & 31
	}
	return ret
}

func bech32Checksum(hrp string, data []byte) []byte {
	values := append(bech32HRPExpand(hrp), data...)
	values = append(values, 0, 0, 0, 0, 0, 0)
	polymod := bech32Polymod(values) ^ 1
	res := make([]byte, 6)
	for i := range 6 {
		res[i] = byte((polymod >> (5 * (5 - i))) & 31)
	}
	return res
}
