package snapshot

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/store"
)

func TestRestoreInventory(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "source.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	backup := func(name string) []byte {
		p := filepath.Join(dir, name)
		if err := st.BackupTo(ctx, p); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	standalone := backup("standalone.db")
	if err := st.PutNATSUser(ctx, store.NATSUser{Name: "gate", Account: "ALTERME", PublicKey: "UA", Seed: []byte("SUA")}); err != nil {
		t.Fatal(err)
	}
	noModules := backup("no-modules.db")
	m := `{"manifest":1,"id":"demo","version":"1.0.0","name":"D","summary":"S","kind":"storage","license":"Apache-2.0","image":"example.com/d@sha256:` + strings.Repeat("a", 64) + `","instances":"many","data":{"access":"none"},"storage":{"volume":true,"database":true},"backup":["volume","database"]}`
	inst := store.Instance{
		Name: "test-a", Module: "demo", Version: "1.0.0", Manifest: []byte(m),
		Phase: store.PhaseReady, Desired: store.DesiredRunning, Config: []byte(`{}`), RightsSHA256: "h",
	}
	if err := st.AddInstance(ctx, inst, nil); err != nil {
		t.Fatal(err)
	}
	full := backup("full.db")
	inst.Name, inst.Phase = "test-b", store.PhaseInstalling
	if err := st.AddInstance(ctx, inst, nil); err != nil {
		t.Fatal(err)
	}
	inst.Name, inst.Phase = "test-c", store.PhaseReady
	inst.Manifest = []byte(strings.Replace(m, `["volume","database"]`, "[]", 1))
	if err := st.AddInstance(ctx, inst, nil); err != nil {
		t.Fatal(err)
	}
	mixed := backup("mixed.db")
	const (
		row       = `{"name":"test-a","has_db":true,"has_volume":true}`
		empty     = `{"format":1,"instances":[]}`
		inventory = `{"format":1,"instances":[` + row + `]}`
		index     = "snapshot.json"
		core      = "core/core.db"
		gate      = "gate/volume.tar.gz"
		db        = "postgres/mod_test_a.dump"
		vol       = "volumes/test-a.tar.gz"
	)
	for _, tc := range []struct {
		name     string
		source   []byte
		manifest string
		files    []string
		wantErr  string
	}{
		{"complete", full, inventory, []string{vol, db, core, index, gate}, ""},
		{"only ready backups", mixed, strings.Replace(inventory, row, row+`,{"name":"test-c","has_db":false,"has_volume":false}`, 1), []string{vol, db, core, index, gate}, ""},
		{"standalone", standalone, empty, []string{index, core}, ""},
		{"gate without modules", noModules, empty, []string{index, core}, gate},
		{"missing inventory", full, inventory, []string{core, gate, db, vol}, index},
		{"missing core", full, inventory, []string{index, gate, db, vol}, core},
		{"missing dump", full, inventory, []string{index, core, gate, vol}, db},
		{"missing volume", full, inventory, []string{index, core, gate, db}, vol},
		{"duplicate file", full, inventory, []string{index, core, gate, vol, db, "./" + db}, db},
		{"duplicate inventory", full, inventory, []string{index, index, core, gate, vol, db}, index},
		{"duplicate instance", full, strings.Replace(inventory, row, row+","+row, 1), []string{index, core, gate, db, vol}, index},
		{"omitted instance", full, empty, []string{index, core, gate}, index},
		{"omitted backup", full, strings.Replace(inventory, "true", "false", 1), []string{index, core, gate, vol}, index},
		{"extra instance", noModules, inventory, []string{index, core, gate, db, vol}, index},
		{"extra dump", noModules, empty, []string{index, core, gate, db}, db},
		{"empty core", nil, empty, []string{core, index}, core},
		{"trailing data", full, inventory + "{}", []string{index, core, gate, db, vol}, index},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			for _, name := range tc.files {
				data := []byte("contents")
				switch name {
				case index:
					data = []byte(tc.manifest)
				case core:
					data = tc.source
				}
				if err := writeTarBytes(tw, name, data, time.Time{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			_, err := extractPayload(t.Context(), tar.NewReader(&buf), t.TempDir())
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
	t.Run("restore refuses missing dump before install", func(t *testing.T) {
		const password = "test snapshot passphrase"
		h := auth.NewHasher(auth.Params{Memory: 1024, Time: 1, Threads: 1}, 1)
		key, err := auth.NewSnapshotKey(ctx, h, password)
		if err != nil {
			t.Fatal(err)
		}
		cfg := RestoreConfig{File: filepath.Join(dir, "snapshot.tar"), Password: password, DataDir: t.TempDir(), BackupsDir: t.TempDir()}
		meta := Meta{Format: ArchiveFormat, KDF: key.KDF, PublicKey: base64.RawURLEncoding.EncodeToString(key.PublicKey)}
		_, err = WriteArchive(cfg.File, dir, meta, key.PublicKey, time.Now(), func(tw *tar.Writer) error {
			for name, data := range map[string][]byte{index: []byte(inventory), core: full, gate: []byte("gate"), vol: []byte("vol")} {
				if err := writeTarBytes(tw, name, data, time.Time{}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := Restore(ctx, cfg); err == nil || !strings.Contains(err.Error(), db) {
			t.Fatalf("want missing dump error, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "core.db")); !os.IsNotExist(err) {
			t.Fatalf("expected no target database, stat: %v", err)
		}
	})
}
