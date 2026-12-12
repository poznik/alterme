package snapshot

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

// Domain errors mapped by HTTP handlers.
var (
	ErrBusy          = errors.New("сейчас выполняется другая операция обслуживания")
	ErrNotFound      = errors.New("снимок не найден")
	ErrNoSnapshotKey = errors.New("ключ снимков ещё не задан — завершите регистрацию")
	ErrBadSettings   = errors.New("некорректные настройки расписания снимков")
)

// Store is what the snapshot manager needs of core SQLite.
type Store interface {
	SnapshotKey(ctx context.Context) (store.SnapshotKey, error)
	BackupTo(ctx context.Context, destPath string) error
	SnapshotSettings(ctx context.Context) (store.SnapshotSettings, error)
	UpdateSnapshotSettings(ctx context.Context, enabled bool, hourUTC, keep int) error
	SetAutoSnapshotRetry(ctx context.Context, hourUTC int, at time.Time, message string) error
	AddSnapshot(ctx context.Context, sn store.Snapshot) error
	Snapshots(ctx context.Context) ([]store.Snapshot, error)
	Snapshot(ctx context.Context, id string) (store.Snapshot, error)
	DeleteSnapshot(ctx context.Context, id string) error
}

// Supervisor is what the snapshot manager needs of the container supervisor.
type Supervisor interface {
	Suspend(ctx context.Context, name string) error
	Resume(ctx context.Context, name string) error
	PackVolume(ctx context.Context, volName, workSubpath, outFilename string) error
	DumpDatabase(ctx context.Context, pgHost, dbName, workSubpath, outFilename string) error
	ContainerName(component string) string
	Record(ctx context.Context, component, kind, message string, exitCode *int)
}

// Config configures a snapshot Manager.
type Config struct {
	Install    string
	Version    string
	BackupsDir string
	PGHost     string
	OpLock     *sync.Mutex
	Store      Store
	Supervisor Supervisor
	Logger     *slog.Logger
	Now        func() time.Time
}

// Item describes one saved snapshot for the API.
type Item struct {
	ID             string    `json:"id"`
	Filename       string    `json:"filename"`
	Kind           string    `json:"kind"`
	SizeBytes      int64     `json:"size_bytes"`
	KeyFingerprint string    `json:"key_fingerprint"`
	CreatedAt      time.Time `json:"created_at"`
}

// SettingsView describes snapshot schedule and retention.
type SettingsView struct {
	Enabled    bool       `json:"enabled"`
	HourUTC    int        `json:"hour_utc"`
	Keep       int        `json:"keep"`
	LastAutoAt *time.Time `json:"last_auto_at,omitempty"`
}

// StatusView is returned by GET /api/snapshots.
type StatusView struct {
	Snapshots             []Item       `json:"snapshots"`
	Settings              SettingsView `json:"settings"`
	Running               bool         `json:"running"`
	LastError             string       `json:"last_error,omitempty"`
	NextRetryAt           *time.Time   `json:"next_retry_at,omitempty"`
	CurrentKeyFingerprint string       `json:"current_key_fingerprint,omitempty"`
}

// Manager creates, rotates and schedules encrypted installation snapshots.
type Manager struct {
	install    string
	version    string
	backupsDir string
	pgHost     string
	opLock     *sync.Mutex
	store      Store
	sup        Supervisor
	logger     *slog.Logger
	now        func() time.Time
	freeBytes  func(string) (uint64, error)

	bgMu  sync.Mutex
	bgCtx context.Context
	wg    sync.WaitGroup

	mu          sync.Mutex
	runningKind string
	lastErr     string
}

// NewManager creates a snapshot Manager.
func NewManager(cfg Config) *Manager {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.OpLock == nil {
		cfg.OpLock = &sync.Mutex{}
	}
	return &Manager{
		install:    cfg.Install,
		version:    cfg.Version,
		backupsDir: cfg.BackupsDir,
		pgHost:     cfg.PGHost,
		opLock:     cfg.OpLock,
		store:      cfg.Store,
		sup:        cfg.Supervisor,
		logger:     cfg.Logger,
		now:        cfg.Now,
		freeBytes:  availableBytes,
		bgCtx:      context.Background(),
	}
}

// Run checks the daily snapshot schedule once a minute until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	m.bgMu.Lock()
	m.bgCtx = ctx
	m.bgMu.Unlock()
	defer m.wg.Wait()

	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.StartCreate(ctx, "auto"); err != nil {
				m.logger.Debug("scheduled snapshot skipped", "err", err)
			}
		}
	}
}

// Wait blocks until background snapshot creation finishes (used in tests).
func (m *Manager) Wait() { m.wg.Wait() }

func scheduledDue(set store.SnapshotSettings, now time.Time) bool {
	if !set.Enabled {
		return false
	}
	if !set.RetryAutoAt.IsZero() {
		return !now.Before(set.RetryAutoAt)
	}
	return now.Hour() == set.HourUTC && !sameUTCDate(set.LastAutoAt.UTC(), now)
}

func sameUTCDate(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// Status returns current snapshot list, schedule settings and runtime state.
func (m *Manager) Status(ctx context.Context) (StatusView, error) {
	rows, err := m.store.Snapshots(ctx)
	if err != nil {
		return StatusView{}, err
	}
	items := make([]Item, 0, len(rows))
	for _, r := range rows {
		items = append(items, Item{
			ID:             r.ID,
			Filename:       r.Filename,
			Kind:           r.Kind,
			SizeBytes:      r.SizeBytes,
			KeyFingerprint: r.KeyFingerprint,
			CreatedAt:      r.CreatedAt,
		})
	}
	set, err := m.store.SnapshotSettings(ctx)
	if err != nil {
		return StatusView{}, err
	}
	sv := SettingsView{Enabled: set.Enabled, HourUTC: set.HourUTC, Keep: set.Keep}
	if !set.LastAutoAt.IsZero() {
		t := set.LastAutoAt
		sv.LastAutoAt = &t
	}
	fp := ""
	if sk, err := m.store.SnapshotKey(ctx); err == nil {
		fp = KeyFingerprint(sk.PublicKey)
	}
	m.mu.Lock()
	running := m.runningKind != ""
	lastErr := m.lastErr
	m.mu.Unlock()
	var retry *time.Time
	if !running && !set.RetryAutoAt.IsZero() {
		retry = &set.RetryAutoAt
		if lastErr == "" {
			lastErr = set.LastAutoError
		}
	}
	return StatusView{
		Snapshots:             items,
		Settings:              sv,
		Running:               running,
		LastError:             lastErr,
		NextRetryAt:           retry,
		CurrentKeyFingerprint: fp,
	}, nil
}

// UpdateSettings updates automatic snapshot schedule and retention, then rotates.
func (m *Manager) UpdateSettings(ctx context.Context, enabled bool, hourUTC, keep int) error {
	if hourUTC < 0 || hourUTC > 23 || keep < 1 || keep > 30 {
		return ErrBadSettings
	}
	if err := m.store.UpdateSnapshotSettings(ctx, enabled, hourUTC, keep); err != nil {
		return err
	}
	m.rotate(ctx, keep)
	return nil
}

// StartCreate starts a manual snapshot or checks whether an automatic one is due.
func (m *Manager) StartCreate(ctx context.Context, kind string) error {
	var hourUTC int
	if kind == "auto" {
		set, err := m.store.SnapshotSettings(ctx)
		if err != nil || !scheduledDue(set, m.now().UTC()) {
			return err
		}
		hourUTC = set.HourUTC
	}
	if kind != "auto" {
		if _, err := m.store.SnapshotKey(ctx); errors.Is(err, store.ErrNotFound) {
			return ErrNoSnapshotKey
		} else if err != nil {
			return err
		}
	}
	if !m.opLock.TryLock() {
		m.mu.Lock()
		autoRunning := m.runningKind == "auto"
		m.mu.Unlock()
		if kind == "auto" && !autoRunning {
			m.retryAuto(ctx, hourUTC, ErrBusy)
		}
		return ErrBusy
	}
	m.mu.Lock()
	m.runningKind = kind
	m.lastErr = ""
	m.mu.Unlock()

	m.bgMu.Lock()
	bg := m.bgCtx
	m.bgMu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.opLock.Unlock()
		defer func() {
			m.mu.Lock()
			m.runningKind = ""
			m.mu.Unlock()
		}()
		sctx, cancel := context.WithTimeout(bg, 30*time.Minute)
		defer cancel()
		if err := m.create(sctx, kind); err != nil {
			if kind == "auto" && errors.Is(err, ErrNoSnapshotKey) {
				return // Initial setup has not completed yet.
			}
			if errors.Is(err, syscall.ENOSPC) {
				err = fmt.Errorf("недостаточно места для снимка: %w", err)
			}
			m.logger.Warn("snapshot failed", "kind", kind, "err", err)
			if kind == "auto" {
				m.retryAuto(sctx, hourUTC, err)
			}
			m.mu.Lock()
			m.lastErr = err.Error()
			m.mu.Unlock()
			if m.sup != nil {
				m.sup.Record(context.WithoutCancel(sctx), "core", system.KindSnapshotFail, err.Error(), nil)
			}
		}
	}()
	return nil
}

func (m *Manager) retryAuto(ctx context.Context, hourUTC int, cause error) {
	retry := m.now().UTC().Add(10 * time.Minute)
	if err := m.store.SetAutoSnapshotRetry(context.WithoutCancel(ctx), hourUTC, retry, cause.Error()); err != nil {
		m.logger.Warn("save snapshot retry", "err", err)
	}
}

func (m *Manager) create(ctx context.Context, kind string) error {
	sk, err := m.store.SnapshotKey(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return ErrNoSnapshotKey
	}
	if err != nil {
		return err
	}
	_, ageRec, err := RecipientFromPublicKey(sk.PublicKey)
	if err != nil {
		return err
	}
	if m.backupsDir == "" {
		return errors.New("каталог снимков не настроен")
	}

	now := m.now().UTC()
	id := newULID(now)
	workSub := "work-" + strings.ToLower(newULID(now))
	workDir := filepath.Join(m.backupsDir, workSub)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	previous, err := m.store.Snapshots(ctx)
	if err != nil {
		return err
	}
	var estimate uint64
	if len(previous) > 0 {
		// Staging files, encrypted payload and final archive coexist.
		estimate = 3 * uint64(previous[0].SizeBytes)
	}
	if err := m.checkSpace(estimate); err != nil {
		return err
	}

	// 1. Online consistent copy of core.db.
	coreDBCopy := filepath.Join(workDir, "core.db")
	if err := m.store.BackupTo(ctx, coreDBCopy); err != nil {
		return err
	}
	rows, err := snapshotInstances(ctx, coreDBCopy, m.sup != nil)
	if err != nil {
		return err
	}

	// 2. Gatekeeper volume (brief clean stop).
	var gateTarPath string
	if m.sup != nil {
		if err := m.sup.Suspend(ctx, "gate"); err != nil {
			return fmt.Errorf("остановка вахтёра: %w", err)
		}
		packErr := m.sup.PackVolume(ctx, m.sup.ContainerName("gate"), workSub, "gate.tar.gz")
		if rerr := m.sup.Resume(context.WithoutCancel(ctx), "gate"); rerr != nil {
			m.logger.Warn("resume gate after snapshot", "err", rerr)
		}
		if packErr != nil {
			return fmt.Errorf("том вахтёра: %w", packErr)
		}
		gateTarPath = filepath.Join(workDir, "gate.tar.gz")
	}

	// 3. Ready module instances, one by one.
	type instFiles struct {
		name      string
		dbName    string
		dbDump    string
		volTar    string
		hasDB     bool
		hasVolume bool
	}
	var backed []instFiles
	var manifestInstances []ManifestInstance
	for _, r := range rows {
		if r.Phase != store.PhaseReady {
			continue
		}
		man, err := manifest.Parse(r.Manifest)
		if err != nil {
			return fmt.Errorf("манифест %s: %w", r.Name, err)
		}
		hasDB := man.BackupDatabase()
		hasVol := man.BackupVolume()
		if hasDB && m.pgHost == "" {
			return fmt.Errorf("невозможно собрать обязательные данные снимка для %s", r.Name)
		}
		manifestInstances = append(manifestInstances, ManifestInstance{
			Name:      r.Name,
			HasDB:     hasDB,
			HasVolume: hasVol,
		})
		if !hasDB && !hasVol {
			continue
		}
		compName := "mod-" + r.Name
		if err := m.sup.Suspend(ctx, compName); err != nil {
			return fmt.Errorf("остановка %s: %w", r.Name, err)
		}
		item := instFiles{name: r.Name, hasDB: hasDB, hasVolume: hasVol}
		var stepErr error
		if hasDB {
			item.dbName = "mod_" + strings.ReplaceAll(r.Name, "-", "_")
			dumpName := "db-" + r.Name + ".dump"
			if stepErr = m.sup.DumpDatabase(ctx, m.pgHost, item.dbName, workSub, dumpName); stepErr == nil {
				item.dbDump = filepath.Join(workDir, dumpName)
			}
		}
		if stepErr == nil && hasVol {
			volTarName := "vol-" + r.Name + ".tar.gz"
			if stepErr = m.sup.PackVolume(ctx, m.sup.ContainerName(compName), workSub, volTarName); stepErr == nil {
				item.volTar = filepath.Join(workDir, volTarName)
			}
		}
		if rerr := m.sup.Resume(context.WithoutCancel(ctx), compName); rerr != nil {
			m.logger.Warn("resume instance after snapshot", "instance", r.Name, "err", rerr)
		}
		if stepErr != nil {
			return fmt.Errorf("снимок %s: %w", r.Name, stepErr)
		}
		backed = append(backed, item)
	}
	if manifestInstances == nil {
		manifestInstances = []ManifestInstance{}
	}

	// 4. Write encrypted outer .tar archive.
	files, err := os.ReadDir(workDir)
	if err != nil {
		return err
	}
	var staged uint64
	for _, file := range files {
		info, err := file.Info()
		if err != nil {
			return err
		}
		if info.Size() == 0 {
			return fmt.Errorf("пустой файл снимка: %s", file.Name())
		}
		staged += uint64(info.Size())
	}
	if err := m.checkSpace(2 * staged); err != nil {
		return err
	}
	filename := fmt.Sprintf("alterme-snapshot-%s-%s.tar", now.Format("20060102-150405Z"), strings.ToLower(id[len(id)-4:]))
	archivePath := filepath.Join(m.backupsDir, "snapshots", filename)
	meta := Meta{
		Format:       ArchiveFormat,
		CreatedAt:    now.Format(time.RFC3339),
		KDF:          sk.KDF,
		PublicKey:    base64.RawURLEncoding.EncodeToString(sk.PublicKey),
		AgeRecipient: ageRec,
	}
	snapManifest := Manifest{
		Format:      ArchiveFormat,
		CreatedAt:   now.Format(time.RFC3339),
		CoreVersion: m.version,
		Install:     m.install,
		Instances:   manifestInstances,
	}
	manifestBytes, err := marshalJSONIndent(snapManifest)
	if err != nil {
		return err
	}

	size, err := WriteArchive(archivePath, workDir, meta, sk.PublicKey, now, func(tw *tar.Writer) error {
		if err := writeTarBytes(tw, "snapshot.json", manifestBytes, now); err != nil {
			return err
		}
		if err := writeTarFile(tw, "core/core.db", coreDBCopy, now); err != nil {
			return err
		}
		if gateTarPath != "" {
			if err := writeTarFile(tw, "gate/volume.tar.gz", gateTarPath, now); err != nil {
				return err
			}
		}
		for _, item := range backed {
			if item.dbDump != "" {
				if err := writeTarFile(tw, "postgres/"+item.dbName+".dump", item.dbDump, now); err != nil {
					return err
				}
			}
			if item.volTar != "" {
				if err := writeTarFile(tw, "volumes/"+item.name+".tar.gz", item.volTar, now); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	if err := m.store.AddSnapshot(ctx, store.Snapshot{
		ID:             id,
		Filename:       filename,
		Kind:           kind,
		SizeBytes:      size,
		KeyFingerprint: KeyFingerprint(sk.PublicKey),
		CreatedAt:      now,
	}); err != nil {
		_ = os.Remove(archivePath)
		return err
	}

	if set, err := m.store.SnapshotSettings(ctx); err == nil {
		m.rotate(ctx, set.Keep)
	}
	if m.sup != nil {
		m.sup.Record(ctx, "core", system.KindSnapshotCreate, filename, nil)
	}
	return nil
}

func (m *Manager) checkSpace(estimate uint64) error {
	free, err := m.freeBytes(m.backupsDir)
	if err != nil {
		return fmt.Errorf("проверка свободного места для снимка: %w", err)
	}
	const mib = 1 << 20
	need := estimate + 4*mib + estimate/100
	if free < need {
		return fmt.Errorf("недостаточно места для снимка: нужно около %d МиБ, свободно %d МиБ", (need+mib-1)/mib, free/mib)
	}
	return nil
}

func (m *Manager) rotate(ctx context.Context, keep int) {
	if keep < 1 {
		keep = 1
	}
	rows, err := m.store.Snapshots(ctx)
	if err != nil || len(rows) <= keep {
		return
	}
	for _, old := range rows[keep:] {
		if m.backupsDir != "" {
			_ = os.Remove(filepath.Join(m.backupsDir, "snapshots", old.Filename))
		}
		_ = m.store.DeleteSnapshot(ctx, old.ID)
	}
}

// OpenDownload opens a snapshot .tar archive for streaming download.
func (m *Manager) OpenDownload(ctx context.Context, id string) (string, *os.File, int64, error) {
	sn, err := m.store.Snapshot(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil, 0, ErrNotFound
	}
	if err != nil {
		return "", nil, 0, err
	}
	p := filepath.Join(m.backupsDir, "snapshots", filepath.Base(sn.Filename))
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, 0, ErrNotFound
	}
	if err != nil {
		return "", nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return "", nil, 0, err
	}
	return sn.Filename, f, st.Size(), nil
}

// Delete removes one snapshot archive and its database row.
func (m *Manager) Delete(ctx context.Context, id string) error {
	sn, err := m.store.Snapshot(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if m.backupsDir != "" {
		if err := os.Remove(filepath.Join(m.backupsDir, "snapshots", filepath.Base(sn.Filename))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return m.store.DeleteSnapshot(ctx, id)
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func newULID(t time.Time) string {
	var b [16]byte
	ms := uint64(t.UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	_, _ = rand.Read(b[6:])

	var out [26]byte
	out[0] = crockford[(b[0]&224)>>5]
	out[1] = crockford[b[0]&31]
	out[2] = crockford[(b[1]&248)>>3]
	out[3] = crockford[((b[1]&7)<<2)|((b[2]&192)>>6)]
	out[4] = crockford[(b[2]&62)>>1]
	out[5] = crockford[((b[2]&1)<<4)|((b[3]&240)>>4)]
	out[6] = crockford[((b[3]&15)<<1)|((b[4]&128)>>7)]
	out[7] = crockford[(b[4]&124)>>2]
	out[8] = crockford[((b[4]&3)<<3)|((b[5]&224)>>5)]
	out[9] = crockford[b[5]&31]
	out[10] = crockford[(b[6]&248)>>3]
	out[11] = crockford[((b[6]&7)<<2)|((b[7]&192)>>6)]
	out[12] = crockford[(b[7]&62)>>1]
	out[13] = crockford[((b[7]&1)<<4)|((b[8]&240)>>4)]
	out[14] = crockford[((b[8]&15)<<1)|((b[9]&128)>>7)]
	out[15] = crockford[(b[9]&124)>>2]
	out[16] = crockford[((b[9]&3)<<3)|((b[10]&224)>>5)]
	out[17] = crockford[b[10]&31]
	out[18] = crockford[(b[11]&248)>>3]
	out[19] = crockford[((b[11]&7)<<2)|((b[12]&192)>>6)]
	out[20] = crockford[(b[12]&62)>>1]
	out[21] = crockford[((b[12]&1)<<4)|((b[13]&240)>>4)]
	out[22] = crockford[((b[13]&15)<<1)|((b[14]&128)>>7)]
	out[23] = crockford[(b[14]&124)>>2]
	out[24] = crockford[((b[14]&3)<<3)|((b[15]&224)>>5)]
	out[25] = crockford[b[15]&31]
	return string(out[:])
}
