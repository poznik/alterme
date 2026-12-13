package gate

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/nats-io/nkeys"
)

const (
	PassIssuer   = "alterme://gate"
	PassAudience = "alterme"
	PassType     = "alterme-pass"
)

// PassClaims are the claims encoded in a signed AlterMe pass JWT.
type PassClaims struct {
	Iss    string            `json:"iss"`
	Aud    string            `json:"aud"`
	JTI    string            `json:"jti"`
	IAT    int64             `json:"iat"`
	EXP    int64             `json:"exp"`
	Kind   string            `json:"kind"`
	Sub    string            `json:"sub"`
	Place  *string           `json:"place,omitempty"`
	Bearer string            `json:"bearer"`
	CNF    *PassConfirmation `json:"cnf,omitempty"`
	Read   []string          `json:"read"`
	Write  []string          `json:"write"`
	Acts   []string          `json:"acts"`
	Press  *PassPress        `json:"press,omitempty"`
}

// PassPress names the executor a press pass is addressed to (decision 125).
type PassPress struct {
	Executor string `json:"executor"`
}

// PassConfirmation binds a member or service pass to the caller's public NKey.
type PassConfirmation struct {
	JWK PassJWK `json:"jwk"`
}

// PassJWK is the public Ed25519 key embedded in cnf.jwk.
type PassJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
}

func publicUserKey(nkey string) ([]byte, error) {
	if len(nkey) != 56 {
		return nil, fmt.Errorf("gate: invalid public user NKey")
	}
	raw, err := nkeys.Decode(nkeys.PrefixByteUser, []byte(nkey))
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("gate: invalid public user NKey")
	}
	canonical, err := nkeys.Encode(nkeys.PrefixByteUser, raw)
	if err != nil || string(canonical) != nkey {
		return nil, fmt.Errorf("gate: invalid public user NKey")
	}
	return raw, nil
}

func passConfirmation(nkey string) (*PassConfirmation, error) {
	raw, err := publicUserKey(nkey)
	if err != nil {
		return nil, err
	}
	return &PassConfirmation{
		JWK: PassJWK{Kty: "OKP", Crv: "Ed25519", X: base64.RawURLEncoding.EncodeToString(raw)},
	}, nil
}

// SignPass signs claims with the Ed25519 seed and kid as an EdDSA JWT.
func SignPass(seed []byte, kid string, c PassClaims) (string, error) {
	if len(seed) != ed25519.SeedSize {
		return "", fmt.Errorf("gate: bad seed length %d", len(seed))
	}
	if (c.Kind == "press") != (c.Press != nil) {
		return "", fmt.Errorf("gate: only a press pass names an executor")
	}
	if c.Press != nil && (c.Press.Executor == "" || len(c.Read) != 0) {
		return "", fmt.Errorf("gate: a press pass needs an executor and reads nothing")
	}
	switch c.Kind {
	case "member", "service", "press":
		if c.CNF == nil || c.CNF.JWK.Kty != "OKP" || c.CNF.JWK.Crv != "Ed25519" {
			return "", fmt.Errorf("gate: pass requires a public Ed25519 confirmation key")
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(c.CNF.JWK.X)
		if err != nil || len(raw) != ed25519.PublicKeySize || base64.RawURLEncoding.EncodeToString(raw) != c.CNF.JWK.X {
			return "", fmt.Errorf("gate: invalid Ed25519 confirmation key")
		}
	case "canary":
		if c.CNF != nil {
			return "", fmt.Errorf("gate: a canary pass has no confirmation key")
		}
	default:
		return "", fmt.Errorf("gate: unknown pass kind")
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
