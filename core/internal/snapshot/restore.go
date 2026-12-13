package snapshot

import (
	"archive/tar"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/instances"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

// Restore errors.
var (
	ErrAlreadyInitialized = errors.New("установка уже настроена — восстановление возможно только на пустую установку")
	ErrWrongPassword      = errors.New("неверный пароль снимков")
)

// RestoreConfig configures an offline installation restore from a snapshot .tar.
type RestoreConfig struct {
	File       string
	Password   string
	Install    string
	Version    string
	DataDir    string
	RunDir     string
	BackupsDir string
	DockerAddr string
	Logger     *slog.Logger
}

func marshalJSONIndent(v any) ([]byte, error) {
	return json.MarshalIndent(v, "", "  ")
}

// Restore validates the archive and password, unpacks core.db, Postgres dumps,
// gate and module volumes, and runtime files onto a clean installation.
func Restore(ctx context.Context, cfg RestoreConfig) error {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.File == "" {
		return errors.New("не указан файл снимка (--file)")
	}
	if cfg.Password == "" {
		return errors.New("не передан пароль снимков")
	}

	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	dbPath := filepath.Join(cfg.DataDir, "core.db")

	// Refuse if the target core.db already has a registered owner.
	if _, err := os.Stat(dbPath); err == nil {
		existing, err := store.Open(ctx, dbPath)
		if err != nil {
			return fmt.Errorf("проверка целевой базы: %w", err)
		}
		hasOwner, err := existing.HasOwner(ctx)
		_ = existing.Close()
		if err != nil {
			return err
		}
		if hasOwner {
			return ErrAlreadyInitialized
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// Verify the snapshot password immediately via meta.json before decrypting.
	meta, err := ReadMeta(cfg.File)
	if err != nil {
		return err
	}
	pubKey, err := base64.RawURLEncoding.DecodeString(meta.PublicKey)
	if err != nil || len(pubKey) != 32 {
		return errors.New("повреждён открытый ключ в meta.json")
	}
	hasher := auth.NewHasher(auth.SnapshotParams, 1)
	ok, err := auth.CheckSnapshotPassword(ctx, hasher, auth.SnapshotKey{PublicKey: pubKey, KDF: meta.KDF}, cfg.Password)
	if err != nil {
		return err
	}
	if !ok {
		return ErrWrongPassword
	}
	priv, err := auth.SnapshotPrivateKey(ctx, hasher, meta.KDF, cfg.Password)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	workSub := "work-" + strings.ToLower(newULID(now))
	workDir := filepath.Join(cfg.BackupsDir, workSub)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	// Decrypt and extract inner payload into workDir.
	tr, closePayload, err := OpenEncryptedPayload(cfg.File, priv)
	if err != nil {
		return err
	}
	extracted, err := extractPayload(ctx, tr, workDir)
	if cerr := closePayload(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		return err
	}

	// Atomically install restored core.db and clear old WAL/SHM sidecars.
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	if err := copyFileMode(extracted.coreDB, dbPath+".tmp", 0o600); err != nil {
		return err
	}
	if err := os.Rename(dbPath+".tmp", dbPath); err != nil {
		return err
	}

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("открытие восстановленной базы: %w", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.ClearSessions(ctx); err != nil {
		return err
	}
	if err := st.ClearSnapshotRetry(ctx); err != nil {
		return err
	}
	if err := st.MarkAllReadyPendingRestored(ctx); err != nil {
		return err
	}

	// Wait briefly for docker-proxy socket when launched alongside dev-restore.sh.
	d, err := docker.New(cfg.DockerAddr)
	if err != nil {
		return err
	}
	if err := waitForDocker(ctx, d); err != nil {
		return err
	}

	sup := system.New(system.Config{Install: cfg.Install, Docker: d, Journal: st, Logger: cfg.Logger})
	natsComp := system.NewNATS(sup, d, st, filepath.Join(cfg.RunDir, "nats"))
	pgComp := system.NewPostgres(sup, st, filepath.Join(cfg.RunDir, "postgres"))
	gateComp := system.NewGate(sup, natsComp, st, filepath.Join(cfg.RunDir, "instances", "gate"), cfg.Version)
	sup.Add(pgComp)

	if err := sup.EnsureNetwork(ctx); err != nil {
		return fmt.Errorf("сеть установки: %w", err)
	}
	if err := sup.ReconcileComponent(ctx, pgComp.Name()); err != nil {
		return fmt.Errorf("запуск Postgres: %w", err)
	}
	if err := waitForPostgres(ctx, pgComp); err != nil {
		return fmt.Errorf("готовность Postgres: %w", err)
	}

	// Restore gatekeeper volume and config files.
	if err := gateComp.Prepare(ctx, false); err != nil {
		return fmt.Errorf("файлы вахтёра: %w", err)
	}
	if extracted.gateVol != "" {
		if err := sup.UnpackVolume(ctx, sup.ContainerName("gate"), workSub, filepath.Base(extracted.gateVol), sup.Labels("system", "gate")); err != nil {
			return fmt.Errorf("том вахтёра: %w", err)
		}
	}

	// Restore ready instances: DB dumps, volumes, runtime files, and NATS config.
	rows, err := st.Instances(ctx)
	if err != nil {
		return err
	}
	users, err := st.NATSUsers(ctx)
	if err != nil {
		return err
	}
	// Decision 119: the timezone lives in core.db and travels with the snapshot.
	timezone, err := st.Timezone(ctx)
	if err != nil {
		return err
	}
	var allInsts []manifest.Instance
	for _, r := range rows {
		if r.Phase != store.PhaseReady {
			continue
		}
		man, err := manifest.Parse(r.Manifest)
		if err != nil {
			return fmt.Errorf("манифест %s: %w", r.Name, err)
		}
		allInsts = append(allInsts, manifest.Instance{Name: r.Name, Manifest: man})

		if man.Storage.Database {
			dbName := instances.DBName(r.Name)
			if err := instances.EnsureDatabase(ctx, pgComp, r.Name, string(r.DBPassword)); err != nil {
				return fmt.Errorf("база %s: %w", r.Name, err)
			}
			if dumpName, ok := extracted.pgDumps[dbName+".dump"]; ok {
				if err := sup.RestoreDatabase(ctx, pgComp.Host(), dbName, workSub, dumpName); err != nil {
					return fmt.Errorf("восстановление базы %s: %w", r.Name, err)
				}
			}
		}

		if volName, ok := extracted.instVols[r.Name+".tar.gz"]; ok {
			volLabels := sup.Labels("module", "mod-"+r.Name)
			volLabels["alterme.instance"] = r.Name
			if err := sup.UnpackVolume(ctx, sup.ContainerName("mod-"+r.Name), workSub, volName, volLabels); err != nil {
				return fmt.Errorf("том %s: %w", r.Name, err)
			}
		}

		u, ok := natsconf.User(users, natsconf.ModuleUser(r.Name))
		if !ok {
			return fmt.Errorf("учётка шины для %s не найдена", r.Name)
		}
		secrets, err := st.InstanceSecrets(ctx, r.Name)
		if err != nil {
			return err
		}
		dbName := ""
		if man.Storage.Database {
			dbName = instances.DBName(r.Name)
		}
		if err := instances.WriteFiles(
			filepath.Join(cfg.RunDir, "instances"), r.Name, natsComp.URL(),
			u.Seed, r.Config, secrets, pgComp.Host(), dbName, r.DBPassword, r.ProxyKey, timezone,
		); err != nil {
			return fmt.Errorf("файлы %s: %w", r.Name, err)
		}
	}

	perms := make(map[string]manifest.Permissions, len(allInsts)+1)
	perms[natsconf.UserGate] = manifest.GatePermissions(allInsts)
	for _, self := range allInsts {
		perms[natsconf.ModuleUser(self.Name)] = manifest.Rights(self, allInsts)
	}
	if _, err := natsconf.Write(filepath.Join(cfg.RunDir, "nats"), natsconf.Render(users, natsconf.DefaultSettings, perms)); err != nil {
		return fmt.Errorf("конфигурация NATS: %w", err)
	}
	return nil
}

type payloadFiles struct {
	coreDB   string
	gateVol  string
	pgDumps  map[string]string // "<db>.dump" -> base filename in workDir
	instVols map[string]string // "<instance>.tar.gz" -> base filename in workDir
}

func extractPayload(ctx context.Context, tr *tar.Reader, workDir string) (payloadFiles, error) {
	out := payloadFiles{
		pgDumps:  map[string]string{},
		instVols: map[string]string{},
	}
	var m Manifest
	files := make(map[string]bool)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, fmt.Errorf("чтение содержимого снимка: %w", err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		clean := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, "/") || strings.Contains(clean, "\\") {
			return out, fmt.Errorf("небезопасный путь в архиве: %q", hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg || hdr.Size == 0 {
			return out, fmt.Errorf("пустой или недопустимый файл в снимке: %q", clean)
		}
		if files[clean] {
			return out, fmt.Errorf("повтор файла в снимке: %q", clean)
		}
		files[clean] = true
		switch {
		case clean == "snapshot.json":
			if hdr.Size > 1<<20 {
				return out, errors.New("слишком большой snapshot.json")
			}
			data, err := io.ReadAll(tr)
			if err != nil {
				return out, err
			}
			if err := json.Unmarshal(data, &m); err != nil {
				return out, fmt.Errorf("snapshot.json: %w", err)
			}
			if m.Format != ArchiveFormat {
				return out, fmt.Errorf("неподдерживаемый формат манифеста снимка: %d", m.Format)
			}
		case clean == "core/core.db":
			dst := filepath.Join(workDir, "core.db")
			if err := writeReaderFile(dst, tr, 0o600); err != nil {
				return out, err
			}
			out.coreDB = dst
		case clean == "gate/volume.tar.gz":
			dst := filepath.Join(workDir, "gate.tar.gz")
			if err := writeReaderFile(dst, tr, 0o644); err != nil {
				return out, err
			}
			out.gateVol = dst
		case strings.HasPrefix(clean, "postgres/"):
			base := path.Base(clean)
			if path.Dir(clean) != "postgres" || !strings.HasSuffix(base, ".dump") || strings.Contains(base, "..") {
				return out, fmt.Errorf("недопустимый путь дампа %q", clean)
			}
			local := "pg-" + base
			if err := writeReaderFile(filepath.Join(workDir, local), tr, 0o644); err != nil {
				return out, err
			}
			out.pgDumps[base] = local
		case strings.HasPrefix(clean, "volumes/"):
			base := path.Base(clean)
			if path.Dir(clean) != "volumes" || !strings.HasSuffix(base, ".tar.gz") || strings.Contains(base, "..") {
				return out, fmt.Errorf("недопустимый путь тома %q", clean)
			}
			local := "vol-" + base
			if err := writeReaderFile(filepath.Join(workDir, local), tr, 0o644); err != nil {
				return out, err
			}
			out.instVols[base] = local
		}
	}
	return out, checkInventory(ctx, out.coreDB, m, files)
}

// Check the unpacked copy before replacing any target files.
func checkInventory(ctx context.Context, dbPath string, m Manifest, files map[string]bool) error {
	if m.Instances == nil {
		return errors.New("в снимке отсутствует snapshot.json или список instances")
	}
	if dbPath == "" {
		return errors.New("в снимке отсутствует core/core.db")
	}
	delete(files, "snapshot.json")
	delete(files, "core/core.db")
	listed := make(map[string]ManifestInstance, len(m.Instances))
	for _, entry := range m.Instances {
		if _, ok := listed[entry.Name]; ok {
			return fmt.Errorf("повтор экземпляра %q в snapshot.json", entry.Name)
		}
		listed[entry.Name] = entry
	}

	rows, err := snapshotInstances(ctx, dbPath, files["gate/volume.tar.gz"])
	if err != nil {
		return err
	}
	delete(files, "gate/volume.tar.gz")
	for _, r := range rows {
		if r.Phase != store.PhaseReady {
			continue
		}
		man, err := manifest.Parse(r.Manifest)
		if err != nil {
			return fmt.Errorf("манифест %s: %w", r.Name, err)
		}
		item, ok := listed[r.Name]
		if !ok || item.HasDB != man.BackupDatabase() || item.HasVolume != man.BackupVolume() {
			return fmt.Errorf("snapshot.json не соответствует core/core.db для экземпляра %q", r.Name)
		}
		delete(listed, r.Name)
		if item.HasDB {
			name := "postgres/" + instances.DBName(r.Name) + ".dump"
			if !files[name] {
				return fmt.Errorf("в снимке отсутствует %s", name)
			}
			delete(files, name)
		}
		if item.HasVolume {
			name := "volumes/" + r.Name + ".tar.gz"
			if !files[name] {
				return fmt.Errorf("в снимке отсутствует %s", name)
			}
			delete(files, name)
		}
	}
	for name := range listed {
		return fmt.Errorf("лишний экземпляр %q в snapshot.json", name)
	}
	for name := range files {
		return fmt.Errorf("лишний файл в снимке: %q", name)
	}
	return nil
}

// Read the actual database copy on both paths. Format 1 has no Docker flag.
// A standalone core has neither NATS users nor instances.
func snapshotInstances(ctx context.Context, dbPath string, hasGate bool) ([]store.Instance, error) {
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("проверка core/core.db: %w", err)
	}
	defer func() { _ = st.Close() }()
	rows, err := st.Instances(ctx)
	if err != nil || hasGate {
		return rows, err
	}
	users, err := st.NATSUsers(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) != 0 || len(users) != 0 {
		return nil, errors.New("в снимке отсутствует gate/volume.tar.gz")
	}
	return rows, nil
}

func writeReaderFile(dst string, r io.Reader, mode os.FileMode) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func copyFileMode(src, dst string, mode os.FileMode) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return writeReaderFile(dst, f, mode)
}

func waitForDocker(ctx context.Context, d *docker.Client) error {
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := d.Ping(ctx)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("docker-proxy недоступен: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func waitForPostgres(ctx context.Context, pg *system.Postgres) error {
	deadline := time.Now().Add(60 * time.Second)
	for {
		err := pg.Check(ctx)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
