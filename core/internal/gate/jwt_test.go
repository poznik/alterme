package gate

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nkeys"
)

type sampleFile struct {
	JWKS    JWKS     `json:"jwks"`
	Now     int64    `json:"now"`
	Member  []string `json:"member"`
	Service []string `json:"service"`
	Canary  []string `json:"canary"`
}

// fixtureUserNKey derives a public NKey from an intentionally synthetic seed.
func fixtureUserNKey(t *testing.T, fill byte) string {
	t.Helper()
	private := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{fill}, ed25519.SeedSize))
	nkey, err := nkeys.Encode(nkeys.PrefixByteUser, private.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	return string(nkey)
}

func buildDeterministicSample(t *testing.T) sampleFile {
	t.Helper()
	seed := bytes.Repeat([]byte{0x42}, 32)
	now := time.Unix(1765346400, 0).UTC()
	rec, err := KeyFromSeed(seed, now)
	if err != nil {
		t.Fatal(err)
	}
	jwk, err := rec.PublicJWK()
	if err != nil {
		t.Fatal(err)
	}
	place := "pl_family-group"
	memberCNF, err := passConfirmation(fixtureUserNKey(t, 0x43))
	if err != nil {
		t.Fatal(err)
	}
	serviceCNF, err := passConfirmation(fixtureUserNKey(t, 0x44))
	if err != nil {
		t.Fatal(err)
	}
	memberTok, err := SignPass(rec.PrivateKey, rec.KID, PassClaims{
		JTI:    "01JF4A00000000000000000001",
		IAT:    now.Unix(),
		EXP:    now.Add(5 * time.Minute).Unix(),
		Kind:   "member",
		Sub:    "m_alice",
		Place:  &place,
		Bearer: "assistant",
		CNF:    memberCNF,
		Read:   []string{"family"},
		Write:  []string{"family"},
		Acts:   []string{"calendar.write"},
	})
	if err != nil {
		t.Fatal(err)
	}
	serviceTok, err := SignPass(rec.PrivateKey, rec.KID, PassClaims{
		JTI:    "01JF4A00000000000000000002",
		IAT:    now.Unix(),
		EXP:    now.Add(5 * time.Minute).Unix(),
		Kind:   "service",
		Sub:    "summary",
		Bearer: "summary",
		CNF:    serviceCNF,
		Read:   []string{"work"},
		Write:  []string{"work"},
		Acts:   []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	canaryTok, err := SignPass(rec.PrivateKey, rec.KID, PassClaims{
		JTI:    "01JF4A00000000000000000003",
		IAT:    now.Unix(),
		EXP:    now.Add(time.Minute).Unix(),
		Kind:   "canary",
		Sub:    "gate",
		Bearer: "gate",
		Read:   []string{"family"},
		Write:  []string{},
		Acts:   []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sampleFile{
		JWKS:    JWKS{Keys: []JWK{jwk}},
		Now:     now.Unix() + 10,
		Member:  strings.Split(memberTok, "."),
		Service: strings.Split(serviceTok, "."),
		Canary:  strings.Split(canaryTok, "."),
	}
}

func TestSampleJWTMatchesTestdata(t *testing.T) {
	want := buildDeterministicSample(t)
	path := filepath.Join("testdata", "sample.json")
	if os.Getenv("UPDATE_GATE_SAMPLE") == "1" {
		b, err := json.MarshalIndent(want, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var got sampleFile
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	wantB, _ := json.Marshal(want)
	gotB, _ := json.Marshal(got)
	if !bytes.Equal(wantB, gotB) {
		t.Fatalf("testdata/sample.json is stale; run with UPDATE_GATE_SAMPLE=1\ngot:  %s\nwant: %s", gotB, wantB)
	}
}
