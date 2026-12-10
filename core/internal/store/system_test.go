package store

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func TestNATSUsers(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0).UTC()
	if err := s.PutNATSUser(ctx, NATSUser{Name: "core", Account: "ALTERME", PublicKey: "UA", Seed: []byte("SUA"), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutNATSUser(ctx, NATSUser{Name: "core-sys", Account: "SYS", PublicKey: "UB", Seed: []byte("SUB"), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	// Rotation replaces the keys of an existing user.
	if err := s.PutNATSUser(ctx, NATSUser{Name: "core", Account: "ALTERME", PublicKey: "UC", Seed: []byte("SUC"), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	users, err := s.NATSUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 2 || users[0].Name != "core" || users[0].PublicKey != "UC" || users[1].Account != "SYS" {
		t.Fatalf("users: %+v", users)
	}
	if err := s.PutNATSUser(ctx, NATSUser{Name: "x", Account: "OTHER", PublicKey: "UD", Seed: []byte("S"), CreatedAt: now}); err == nil {
		t.Fatal("unknown account accepted")
	}
}

func TestComponentSecretCreatedOnce(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	calls := 0
	gen := func() ([]byte, error) { calls++; return []byte{byte(calls)}, nil }
	a, err := s.ComponentSecret(ctx, "postgres.superuser", time.Now(), gen)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.ComponentSecret(ctx, "postgres.superuser", time.Now(), gen)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) || calls != 1 {
		t.Fatalf("secret changed: %v %v, generated %d times", a, b, calls)
	}
}

func TestComponentEvents(t *testing.T) {
	s, _ := openTemp(t)
	ctx := context.Background()
	base := time.Unix(1_800_000_000, 0).UTC()
	code := 137
	for i, kind := range []string{"created", "exited", "restarted"} {
		e := ComponentEvent{At: base.Add(time.Duration(i) * time.Minute), Component: "nats", Kind: kind}
		if kind == "exited" {
			e.ExitCode = &code
		}
		if _, err := s.AddComponentEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ComponentEvents(ctx, 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Kind != "restarted" || got[1].ExitCode == nil || *got[1].ExitCode != 137 {
		t.Fatalf("newest two: %+v", got)
	}
	older, err := s.ComponentEvents(ctx, 10, got[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(older) != 1 || older[0].Kind != "created" || older[0].ExitCode != nil {
		t.Fatalf("older: %+v", older)
	}
	if has, _ := s.HasComponentEvents(ctx, "nats"); !has {
		t.Fatal("nats has events")
	}
	if has, _ := s.HasComponentEvents(ctx, "postgres"); has {
		t.Fatal("postgres has none")
	}
	n, err := s.DeleteComponentEventsBefore(ctx, base.Add(90*time.Second))
	if err != nil || n != 2 {
		t.Fatalf("deleted %d, %v", n, err)
	}
}
