package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
)

// Crockford base32: no I, L, O, U.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

const codeLen = 16 // 80 bits

// NewSetupCode returns a fresh one-time code formatted for display,
// XXXX-XXXX-XXXX-XXXX, and the hash to store.
func NewSetupCode() (display string, hash []byte) {
	raw := randomBytes(codeLen)
	var b strings.Builder
	for i, r := range raw {
		if i > 0 && i%4 == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(crockford[r&31])
	}
	display = b.String()
	norm, _ := NormalizeSetupCode(display)
	return display, HashSetupCode(norm)
}

// NormalizeSetupCode turns what a person typed into the canonical code: case,
// spaces and dashes do not matter, O reads as 0, I and L as 1. ok is false if
// the input cannot be a code.
func NormalizeSetupCode(input string) (code string, ok bool) {
	var b strings.Builder
	for _, r := range strings.ToUpper(input) {
		switch {
		case r == '-' || r == ' ' || r == '\t':
			continue
		case r == 'O':
			r = '0'
		case r == 'I' || r == 'L':
			r = '1'
		}
		if !strings.ContainsRune(crockford, r) {
			return "", false
		}
		b.WriteRune(r)
	}
	if b.Len() != codeLen {
		return "", false
	}
	return b.String(), true
}

// HashSetupCode hashes a normalized code for storage.
func HashSetupCode(code string) []byte {
	sum := sha256.Sum256([]byte("alterme-setup-code\x00" + code))
	return sum[:]
}

// NewSessionToken returns a random session token for the cookie and its hash
// for the database.
func NewSessionToken() (token string, hash []byte) {
	token = base64.RawURLEncoding.EncodeToString(randomBytes(32))
	return token, HashSessionToken(token)
}

// HashSessionToken hashes a session token for lookup.
func HashSessionToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
