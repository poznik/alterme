package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestMigrateLegacyInbox(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "core.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:7] {
		if _, err := db.ExecContext(ctx, m.sql); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, "PRAGMA user_version = 7"); err != nil {
		t.Fatal(err)
	}
	insert := func(db *sql.DB, name, manifest string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO instances (name, module, version, manifest, phase, desired, config, rights_sha256, consented_at, created_at)
			VALUES (?, 'demo', '1.0.0', ?, 'ready', 'running', x'7b7d', 'original', 1, 0)`, name, []byte(manifest)); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{
		"enabled":  `{"storage": {"inbox": true}}`,
		"disabled": `{"storage": {"inbox": false}}`,
		"invalid":  `{"storage":`,
		"nul":      "{}\x00bad",
		"scalar":   `{"storage": null}`,
		"array":    `[ ]`,
	}
	for name, manifest := range want {
		insert(db, name, manifest)
	}
	insert(db, "missing", `{}`)
	want["missing"] = `{"storage":{"inbox":true}}`
	insert(db, "existing", `{"id":"demo","storage":{"volume":true}}`)
	want["existing"] = `{"id":"demo","storage":{"volume":true,"inbox":true}}`
	if _, err := db.ExecContext(ctx, `
		INSERT INTO instance_backups (id, instance, module, version, manifest, config, secrets, rights_sha256, consented_at, has_db, has_volume, created_at)
		SELECT name, name, module, version, manifest, config, x'7b7d', 'backup', 2, 0, 0, 0 FROM instances`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	insert(s.db, "new", `{}`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check := func(query, name, manifest, hash string) {
		t.Helper()
		var got, kind, consent string
		if err := s.db.QueryRowContext(ctx, query, name).Scan(&got, &kind, &consent); err != nil {
			t.Fatal(err)
		}
		if got != manifest || kind != "blob" || consent != hash {
			t.Errorf("%s/%s: got %q (%s), hash %q, want %q (blob)", name, hash, got, kind, consent, manifest)
		}
	}
	const instance = "SELECT manifest, typeof(manifest), rights_sha256 FROM instances WHERE name = ?"
	const backup = "SELECT manifest, typeof(manifest), rights_sha256 FROM instance_backups WHERE id = ?"
	for name, manifest := range want {
		check(instance, name, manifest, "original")
		check(backup, name, manifest, "backup")
	}
	check(instance, "new", `{}`, "original")
}
