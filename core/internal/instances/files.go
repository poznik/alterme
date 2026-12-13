package instances

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type instanceFile struct {
	Instance string `json:"instance"`
	NATSURL  string `json:"nats_url"`
	Contract int    `json:"contract"`
}

type dbFile struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Database string `json:"database"`
	User     string `json:"user"`
	Password string `json:"password"`
}

// InstanceDir returns the directory holding the runtime files of an instance.
func InstanceDir(root, name string) string {
	return filepath.Join(root, name)
}

// WriteFiles writes the instance's /run/alterme files atomically with mode 0444.
func WriteFiles(
	root, name, natsURL string,
	seed, configJSON []byte,
	secrets map[string][]byte,
	pgHost, dbName string, dbPass []byte,
	proxyKey []byte,
	timezone string,
) error {
	if root == "" {
		return nil
	}
	if err := ensureDir(root, 0o755); err != nil {
		return err
	}
	dir := InstanceDir(root, name)
	if err := ensureDir(dir, 0o755); err != nil {
		return err
	}

	instBody, err := json.Marshal(instanceFile{
		Instance: name,
		NATSURL:  natsURL,
		Contract: 1,
	})
	if err != nil {
		return err
	}
	if err := writeReadOnly(filepath.Join(dir, "instance.json"), instBody); err != nil {
		return err
	}
	if len(seed) > 0 {
		if err := writeReadOnly(filepath.Join(dir, "nats.creds"), seed); err != nil {
			return err
		}
	}
	if len(configJSON) == 0 {
		configJSON = []byte("{}")
	}
	if err := WriteConfigFile(root, name, configJSON); err != nil {
		return err
	}
	if err := WriteSecretsFiles(root, name, secrets); err != nil {
		return err
	}
	if err := WriteInstallationFile(root, name, timezone); err != nil {
		return err
	}
	if len(proxyKey) > 0 {
		// The core and module can have different UIDs. The volume subpath
		// confines this read-only file to the core and its own module.
		if err := writeReadOnly(filepath.Join(dir, "proxy.key"), proxyKey); err != nil {
			return err
		}
	}
	if dbName != "" {
		dbBody, err := json.Marshal(dbFile{
			Host:     pgHost,
			Port:     5432,
			Database: dbName,
			User:     dbName,
			Password: string(dbPass),
		})
		if err != nil {
			return err
		}
		if err := writeReadOnly(filepath.Join(dir, "db.json"), dbBody); err != nil {
			return err
		}
	}
	return nil
}

// WriteConfigFile updates only config.json atomically.
func WriteConfigFile(root, name string, configJSON []byte) error {
	if root == "" {
		return nil
	}
	dir := InstanceDir(root, name)
	if err := ensureDir(dir, 0o755); err != nil {
		return err
	}
	return writeReadOnly(filepath.Join(dir, "config.json"), configJSON)
}

// WriteSecretsFiles writes each secret into secrets/<key> and removes stale keys.
func WriteSecretsFiles(root, name string, secrets map[string][]byte) error {
	if root == "" {
		return nil
	}
	secDir := filepath.Join(InstanceDir(root, name), "secrets")
	if err := ensureDir(secDir, 0o755); err != nil {
		return err
	}
	for k, v := range secrets {
		if strings.ContainsAny(k, "/\\") || strings.HasPrefix(k, ".") {
			return fmt.Errorf("недопустимый ключ секрета %q", k)
		}
		if err := writeReadOnly(filepath.Join(secDir, k), v); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(secDir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if _, ok := secrets[e.Name()]; !ok {
				p := filepath.Join(secDir, e.Name())
				_ = os.Chmod(p, 0o644)
				_ = os.Remove(p)
			}
		}
	}
	return nil
}

// RemoveFiles removes the runtime directory of an instance.
func RemoveFiles(root, name string) error {
	if root == "" {
		return nil
	}
	dir := InstanceDir(root, name)
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

func ensureDir(dir string, mode os.FileMode) error {
	if err := os.MkdirAll(dir, mode); err != nil {
		return fmt.Errorf("каталог %s: %w", dir, err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		return fmt.Errorf("права каталога %s: %w", dir, err)
	}
	return nil
}

func writeReadOnly(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("файл %s: %w", path, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	if err := tmp.Chmod(0o444); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	// Make an existing 0444 file replaceable on filesystems that honor read-only bits.
	_ = os.Chmod(path, 0o644)
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	return nil
}
