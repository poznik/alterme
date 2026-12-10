package gate

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
)

const (
	PassIssuer   = "alterme://gate"
	PassAudience = "alterme"
	PassType     = "alterme-pass"
)

// PassClaims are the claims encoded in a signed AlterMe pass JWT.
type PassClaims struct {
	Iss    string   `json:"iss"`
	Aud    string   `json:"aud"`
	JTI    string   `json:"jti"`
	IAT    int64    `json:"iat"`
	EXP    int64    `json:"exp"`
	Kind   string   `json:"kind"`
	Sub    string   `json:"sub"`
	Place  *string  `json:"place,omitempty"`
	Bearer string   `json:"bearer"`
	Read   []string `json:"read"`
	Write  []string `json:"write"`
	Acts   []string `json:"acts"`
}

// SignPass signs claims with the Ed25519 seed and kid as an EdDSA JWT.
func SignPass(seed []byte, kid string, c PassClaims) (string, error) {
	if len(seed) != ed25519.SeedSize {
		return "", fmt.Errorf("gate: bad seed length %d", len(seed))
	}
	if c.Iss == "" {
		c.Iss = PassIssuer
	}
	if c.Aud == "" {
		c.Aud = PassAudience
	}
	if c.Read == nil {
		c.Read = []string{}
	}
	if c.Write == nil {
		c.Write = []string{}
	}
	if c.Acts == nil {
		c.Acts = []string{}
	}
	hdrJSON, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}{
		Alg: "EdDSA",
		Typ: PassType,
		Kid: kid,
	})
	if err != nil {
		return "", err
	}
	payJSON, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	hdr := base64.RawURLEncoding.EncodeToString(hdrJSON)
	pay := base64.RawURLEncoding.EncodeToString(payJSON)
	signingInput := hdr + "." + pay
	priv := ed25519.NewKeyFromSeed(seed)
	sig := ed25519.Sign(priv, []byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
