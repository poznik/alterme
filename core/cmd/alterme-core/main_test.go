package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/poznik/alterme/core/internal/auth"
)

func TestSetupCodeCommand(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	var out, errOut bytes.Buffer

	if code := run([]string{"setup-code", "--data", data}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	first := strings.TrimSpace(out.String())
	if _, ok := auth.NormalizeSetupCode(first); !ok {
		t.Fatalf("printed %q", first)
	}

	out.Reset()
	if code := run([]string{"setup-code", "--data", data}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	second := strings.TrimSpace(out.String())
	if second == first {
		t.Fatal("same code twice")
	}

	st, err := openStore(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	cheap := auth.Params{Memory: 1024, Time: 1, Threads: 1}
	svc := auth.NewService(st, auth.Config{PasswordParams: cheap, SnapshotParams: cheap})
	req := auth.SetupRequest{Code: first, Login: "alice",
		Password: "correct horse battery staple", SnapshotPassword: "another long passphrase here"}
	if _, _, err := svc.Setup(context.Background(), req); err == nil {
		t.Fatal("replaced code still works")
	}
	req.Code = second
	if _, _, err := svc.Setup(context.Background(), req); err != nil {
		t.Fatalf("setup: %v", err)
	}
	_ = st.Close()

	out.Reset()
	errOut.Reset()
	if code := run([]string{"setup-code", "--data", data}, &out, &errOut); code != 1 || out.Len() != 0 {
		t.Fatalf("after owner: exit %d, out %q", code, out.String())
	}
}

func TestVersionAndUnknown(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"version"}, &out, &errOut); code != 0 || strings.TrimSpace(out.String()) != "dev" {
		t.Fatalf("version: %d %q", code, out.String())
	}
	if code := run([]string{"nope"}, &out, &errOut); code != 2 {
		t.Fatalf("unknown command exit %d", code)
	}
}

func TestValidInstall(t *testing.T) {
	for name, want := range map[string]bool{
		"alterme": true, "alterme-smoke": true, "a1": true,
		"": false, "-x": false, "Alter": false, "a_b": false, "a.b": false, "a/b": false,
		strings.Repeat("a", 33): false,
	} {
		if got := validInstall(name); got != want {
			t.Errorf("validInstall(%q) = %v", name, got)
		}
	}
}
