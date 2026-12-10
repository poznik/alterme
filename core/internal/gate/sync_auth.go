package gate

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

const coreSyncSignature = "alterme-core-sync-signature"

// SignCoreSyncMessage authenticates a core snapshot or an answer to a snapshot
// request. A reply is bound to the original request's ce-id.
func SignCoreSyncMessage(msg *nats.Msg, requestID string, sign func([]byte) ([]byte, error)) error {
	input, ok := coreSyncInput(msg, requestID)
	if !ok {
		return errors.New("gate: invalid core sync envelope")
	}
	sig, err := sign(input)
	if err != nil {
		return err
	}
	msg.Header.Set(coreSyncSignature, base64.RawURLEncoding.EncodeToString(sig))
	return nil
}

func coreSyncInput(msg *nats.Msg, requestID string) ([]byte, bool) {
	fields := []string{
		"alterme-core-sync-v1", msg.Subject, msg.Header.Get("ce-type"),
		msg.Header.Get("ce-id"), msg.Header.Get("ce-source"), msg.Header.Get("ce-time"),
		msg.Header.Get("alter-status"), requestID,
	}
	for _, field := range fields {
		if strings.ContainsAny(field, "\r\n") {
			return nil, false
		}
	}
	digest := sha256.Sum256(msg.Data)
	return []byte(strings.Join(append(fields, hex.EncodeToString(digest[:])), "\n")), true
}

func (s *Service) verifyCoreSyncMessage(msg *nats.Msg, requestID string) bool {
	if len(s.corePublicKey) != ed25519.PublicKeySize || msg.Header.Get("ce-source") != "alterme://core" ||
		msg.Header.Get("ce-id") == "" {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, msg.Header.Get("ce-time"))
	if delta := s.now().Sub(at); err != nil || delta < -30*time.Second || delta > 30*time.Second {
		return false
	}
	input, ok := coreSyncInput(msg, requestID)
	if !ok {
		return false
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(msg.Header.Get(coreSyncSignature))
	return err == nil && ed25519.Verify(s.corePublicKey, input, sig)
}
