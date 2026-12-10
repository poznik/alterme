package tlscert

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func TestIssueAndReuse(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	first, err := Ensure(dir, []string{"alterme.example.com", "192.0.2.10"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Issued {
		t.Fatal("first call did not issue")
	}
	leaf := first.Certificate.Leaf
	if got := leaf.NotAfter.Sub(leaf.NotBefore); got > Validity {
		t.Fatalf("validity %v exceeds %v", got, Validity)
	}
	if !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		t.Fatal("no serverAuth usage")
	}
	want := []string{"127.0.0.1", "192.0.2.10", "::1", "alterme.example.com", "localhost"}
	if got := certNames(leaf); !slices.Equal(got, want) {
		t.Fatalf("names = %v, want %v", got, want)
	}
	if info, err := os.Stat(filepath.Join(dir, keyFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %v, %v", info.Mode().Perm(), err)
	}

	again, err := Ensure(dir, []string{"192.0.2.10", "ALTERME.example.com"}, t0.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if again.Issued || again.Fingerprint != first.Fingerprint {
		t.Fatal("certificate replaced without reason")
	}
}

func TestRenewNearExpiry(t *testing.T) {
	dir := t.TempDir()
	first, err := Ensure(dir, nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	early := first.NotAfter.Add(-RenewBefore - time.Hour)
	if r, _ := Ensure(dir, nil, early); r.Issued {
		t.Fatal("renewed too early")
	}
	late := first.NotAfter.Add(-RenewBefore + time.Hour)
	r, err := Ensure(dir, nil, late)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Issued || r.Fingerprint == first.Fingerprint {
		t.Fatal("not renewed 30 days before expiry")
	}
}

func TestRenewOnNewNames(t *testing.T) {
	dir := t.TempDir()
	first, err := Ensure(dir, nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Ensure(dir, []string{"alterme.example.com"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Issued || r.Fingerprint == first.Fingerprint {
		t.Fatal("not reissued for new names")
	}
}

func TestFingerprintFormat(t *testing.T) {
	fp := Fingerprint([]byte("x"))
	if len(fp) != 32*3-1 {
		t.Fatalf("fingerprint = %q", fp)
	}
}
