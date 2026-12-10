// Package tlscert keeps the core's self-signed TLS certificate: it issues one
// on first start and replaces it when it nears expiry or the names change.
package tlscert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// Validity is the longest Apple accepts for any TLS server certificate.
	Validity = 825 * 24 * time.Hour
	// RenewBefore is how close to expiry a certificate is replaced.
	RenewBefore = 30 * 24 * time.Hour

	certFile = "cert.pem"
	keyFile  = "key.pem"
)

// defaultNames are always in the certificate.
var defaultNames = []string{"localhost", "127.0.0.1", "::1"}

// Result is the certificate to serve.
type Result struct {
	Certificate tls.Certificate
	Fingerprint string // SHA-256 of the DER certificate, AA:BB:...
	NotAfter    time.Time
	Issued      bool // a new certificate was written on this call
}

// Names returns the sorted, de-duplicated names for the certificate: the
// defaults plus extra.
func Names(extra []string) []string {
	set := map[string]bool{}
	for _, n := range append(slices.Clone(defaultNames), extra...) {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		if ip := net.ParseIP(n); ip != nil {
			n = ip.String()
		}
		set[n] = true
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// Ensure loads the certificate from dir, or issues a new one when there is
// none, it expires within RenewBefore or its names differ from names.
func Ensure(dir string, extra []string, now time.Time) (Result, error) {
	names := Names(extra)
	certPath, keyPath := filepath.Join(dir, certFile), filepath.Join(dir, keyFile)

	pair, leaf, err := load(certPath, keyPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return Result{}, err
	case leaf.NotAfter.Sub(now) > RenewBefore && slices.Equal(certNames(leaf), names):
		return result(pair, leaf, false), nil
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Result{}, fmt.Errorf("tlscert: %w", err)
	}
	certPEM, keyPEM, err := issue(names, now)
	if err != nil {
		return Result{}, err
	}
	if err := writeFile(keyPath, keyPEM, 0o600); err != nil {
		return Result{}, err
	}
	if err := writeFile(certPath, certPEM, 0o644); err != nil {
		return Result{}, err
	}
	pair, leaf, err = load(certPath, keyPath)
	if err != nil {
		return Result{}, err
	}
	return result(pair, leaf, true), nil
}

func result(pair tls.Certificate, leaf *x509.Certificate, issued bool) Result {
	return Result{Certificate: pair, Fingerprint: Fingerprint(leaf.Raw), NotAfter: leaf.NotAfter, Issued: issued}
}

// Fingerprint formats the SHA-256 of a DER certificate as colon-separated hex.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

func load(certPath, keyPath string) (tls.Certificate, *x509.Certificate, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("tlscert: load: %w", err)
	}
	return pair, pair.Leaf, nil
}

func certNames(c *x509.Certificate) []string {
	var out []string
	out = append(out, c.DNSNames...)
	for _, ip := range c.IPAddresses {
		out = append(out, ip.String())
	}
	return Names(out)
}

func issue(names []string, now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("tlscert: key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, fmt.Errorf("tlscert: serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "AlterMe"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(Validity - time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("tlscert: create: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("tlscert: marshal key: %w", err)
	}
	var cb, kb bytes.Buffer
	_ = pem.Encode(&cb, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	_ = pem.Encode(&kb, &pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return cb.Bytes(), kb.Bytes(), nil
}

// writeFile replaces path atomically with data.
func writeFile(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return fmt.Errorf("tlscert: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("tlscert: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("tlscert: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("tlscert: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("tlscert: %w", err)
	}
	return nil
}
