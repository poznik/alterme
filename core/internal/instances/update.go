package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/volume"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

const maxInstanceBackups = 3

// UpdateOption describes one newer version available in the catalog for an instance.
type UpdateOption struct {
	Version        string              `json:"version"`
	Summary        string              `json:"summary"`
	Rights         []manifest.Line     `json:"rights"`
	RightsSHA256   string              `json:"rights_sha256"`
	Diff           manifest.RightsDiff `json:"diff"`
	NeedsConsent   bool                `json:"needs_consent"`
	ConfigSchema   any                 `json:"config_schema,omitempty"`
	ConfigValid    bool                `json:"config_valid"`
	MissingSecrets []manifest.Secret   `json:"missing_secrets"`
}

// UpdateRequest is the payload of POST /api/instances/{name}/update.
type UpdateRequest struct {
	Version      string            `json:"version"`
	RightsSHA256 string            `json:"rights_sha256,omitempty"`
	Config       map[string]any    `json:"config,omitempty"`
	Secrets      map[string]string `json:"secrets,omitempty"`
}

// BackupSummary describes a saved rollback point of an instance.
type BackupSummary struct {
	ID        string    `json:"id"`
	Version   string    `json:"version"`
	HasDB     bool      `json:"has_db"`
	HasVolume bool      `json:"has_volume"`
	SizeBytes int64     `json:"size_bytes"`
	CreatedAt time.Time `json:"created_at"`
}

// AvailableUpdates returns catalog versions of the instance's module strictly
// newer than its installed version, newest first.
func (m *Manager) AvailableUpdates(ctx context.Context, name string) ([]UpdateOption, error) {
	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrInstanceNotFound
	}
	if err != nil {
		return nil, err
	}
	curMan, err := manifest.Parse(r.Manifest)
	if err != nil {
		return nil, err
	}
	if m.cat == nil {
		return []UpdateOption{}, nil
	}
	var curCfg map[string]any
	_ = json.Unmarshal(r.Config, &curCfg)
	if curCfg == nil {
		curCfg = map[string]any{}
	}
	existingSecrets, err := m.store.InstanceSecrets(ctx, name)
	if err != nil {
		return nil, err
	}

	versions := m.cat.Versions(r.Module)
	out := []UpdateOption{}
	for _, cand := range versions {
		cmp, err := manifest.CompareSemver(cand.Version, r.Version)
		if err != nil || cmp <= 0 {
			continue
		}
		lines := manifest.Consent(cand)
		diff := manifest.DiffRights(curMan, cand)
		_, cfgErr := validateModuleConfig(cand, curCfg)
		missing := []manifest.Secret{}
		for _, s := range cand.Secrets {
			if s.Setup == "login" {
				continue
			}
			if len(existingSecrets[s.Key]) == 0 {
				missing = append(missing, s)
			}
		}
		out = append(out, UpdateOption{
			Version:        cand.Version,
			Summary:        cand.Summary,
			Rights:         lines,
			RightsSHA256:   manifest.RightsHash(lines),
			Diff:           diff,
			NeedsConsent:   diff.NeedsConsent(),
			ConfigSchema:   cand.Config,
			ConfigValid:    cfgErr == nil,
			MissingSecrets: missing,
		})
	}
	return out, nil
}

// Update validates an instance update, locks maintenance, marks op=updating and
// executes the upgrade asynchronously.
func (m *Manager) Update(ctx context.Context, name string, req UpdateRequest) (Summary, error) {
	if !m.opLock.TryLock() {
		return Summary{}, ErrBusy
	}
	keepLock := false
	defer func() {
		if !keepLock {
			m.opLock.Unlock()
		}
	}()

	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return Summary{}, ErrInstanceNotFound
	}
	if err != nil {
		return Summary{}, err
	}
	if r.Phase != store.PhaseReady {
		return Summary{}, ErrInstalling
	}
	if r.Op != "" {
		return Summary{}, ErrBusy
	}
	if m.cat == nil {
		return Summary{}, ErrModuleNotFound
	}
	curMan, err := manifest.Parse(r.Manifest)
	if err != nil {
		return Summary{}, err
	}
	newMan, ok := m.cat.Find(r.Module, req.Version)
	if !ok {
		return Summary{}, ErrModuleNotFound
	}
	cmp, err := manifest.CompareSemver(newMan.Version, r.Version)
	if err != nil || cmp <= 0 {
		return Summary{}, ErrInvalidVersion
	}

	diff := manifest.DiffRights(curMan, newMan)
	newHash := manifest.RightsHash(manifest.Consent(newMan))
	if diff.NeedsConsent() && req.RightsSHA256 != newHash {
		return Summary{}, ErrRightsChanged
	}
	if req.RightsSHA256 != "" && req.RightsSHA256 != newHash {
		return Summary{}, ErrRightsChanged
	}

	rawCfg := req.Config
	if rawCfg == nil {
		_ = json.Unmarshal(r.Config, &rawCfg)
	}
	cleanCfg, err := validateModuleConfig(newMan, rawCfg)
	if err != nil {
		return Summary{}, err
	}
	cfgBytes, err := json.Marshal(cleanCfg)
	if err != nil {
		return Summary{}, err
	}

	existingSecrets, err := m.store.InstanceSecrets(ctx, name)
	if err != nil {
		return Summary{}, err
	}
	mergedSecrets, err := mergeUpdateSecrets(newMan.Secrets, existingSecrets, req.Secrets)
	if err != nil {
		return Summary{}, err
	}

	release, err := m.reserveBus(ctx, name, newMan)
	if err != nil {
		return Summary{}, err
	}
	if err := m.store.SetInstanceOp(ctx, name, store.OpUpdating); err != nil {
		release()
		return Summary{}, err
	}
	r.Op = store.OpUpdating
	consentedAt := r.ConsentedAt
	if diff.NeedsConsent() || req.RightsSHA256 != "" {
		consentedAt = m.now().UTC()
	}

	m.bgMu.Lock()
	bg := m.bgCtx
	m.bgMu.Unlock()
	keepLock = true
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.opLock.Unlock()
		defer release()
		uctx, cancel := context.WithTimeout(bg, installTimeout)
		defer cancel()
		m.updateAsync(uctx, r, curMan, newMan, cfgBytes, newHash, consentedAt, existingSecrets, mergedSecrets)
	}()

	sum, _ := m.summaryOf(r)
	return sum, nil
}

func mergeUpdateSecrets(defs []manifest.Secret, existing map[string][]byte, input map[string]string) (map[string][]byte, error) {
	allowed := make(map[string]manifest.Secret, len(defs))
	for _, s := range defs {
		allowed[s.Key] = s
	}
	for k, v := range input {
		if _, ok := allowed[k]; !ok {
			return nil, fmt.Errorf("%w: неизвестный секрет %q", ErrInvalidSecret, k)
		}
		if v == "" {
			return nil, fmt.Errorf("%w: секрет %q не может быть пустым", ErrInvalidSecret, k)
		}
	}
	out := map[string][]byte{}
	for _, s := range defs {
		if v, ok := input[s.Key]; ok {
			out[s.Key] = []byte(v)
			continue
		}
		if v, ok := existing[s.Key]; ok && len(v) > 0 {
			out[s.Key] = slices.Clone(v)
			continue
		}
		if s.Setup != "login" {
			return nil, fmt.Errorf("%w: %s", ErrMissingSecret, s.Key)
		}
	}
	return out, nil
}

func (m *Manager) updateAsync(
	ctx context.Context,
	r store.Instance,
	curMan, newMan *manifest.Manifest,
	cfgBytes []byte,
	newHash string,
	consentedAt time.Time,
	existingSecrets, mergedSecrets map[string][]byte,
) {
	name := r.Name
	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	compName := componentName(name)
	suspended := false
	fail := func(step string, err error) {
		m.logger.Warn("module update failed", "instance", name, "step", step, "err", err)
		_ = m.store.SetInstanceOp(context.WithoutCancel(ctx), name, store.OpNone)
		if suspended {
			_ = m.sup.Resume(context.WithoutCancel(ctx), compName)
		}
		m.sup.Record(context.WithoutCancel(ctx), compName, system.KindUpdateFailed, step+": "+err.Error(), nil)
	}

	// Pull and verify the new image before stopping the running container.
	if err := m.sup.EnsureImage(ctx, newMan.Image); err != nil {
		fail("образ", err)
		return
	}
	rawUser, err := m.docker.ImageUser(ctx, newMan.Image)
	if err != nil {
		fail("пользователь образа", err)
		return
	}
	newUser, err := ParseUser(rawUser)
	if err != nil {
		fail("пользователь образа", err)
		return
	}
	if err := m.verifyImageManifest(ctx, name, newMan); err != nil {
		fail("манифест", err)
		return
	}

	if err := m.sup.Suspend(ctx, compName); err != nil {
		fail("остановка", err)
		return
	}
	suspended = true

	if err := m.saveBackupPoint(ctx, name, curMan, existingSecrets); err != nil {
		fail("бэкап", err)
		return
	}

	newManBytes, err := json.Marshal(newMan.Raw)
	if err != nil {
		fail("манифест", err)
		return
	}

	dbPass := slices.Clone(r.DBPassword)
	dbName := ""
	if newMan.Storage.Database {
		dbName = DBName(name)
		if len(dbPass) == 0 {
			dbPass, err = generateDBPassword()
			if err != nil {
				fail("база данных", err)
				return
			}
			if err := ensureDatabase(ctx, m.pg, name, string(dbPass)); err != nil {
				fail("база данных", err)
				return
			}
		}
	}

	if newMan.Storage.Volume && !curMan.Storage.Volume {
		vol := m.volumeName(name)
		if err := m.docker.VolumeCreate(ctx, volume.CreateRequest{Name: vol, Labels: m.volumeLabels(name)}); err != nil {
			fail("том", err)
			return
		}
		if err := m.sup.Chown(ctx, vol, newUser); err != nil {
			fail("права тома", err)
			return
		}
	}

	proxyKey := slices.Clone(r.ProxyKey)
	if newMan.UI != nil && len(proxyKey) == 0 {
		proxyKey = newProxyKey()
	}

	if len(newMan.Network.Internet) > 0 {
		if err := m.ensureInternetNetwork(ctx); err != nil {
			fail("сеть интернета", err)
			return
		}
	}

	now := m.now().UTC()
	next := store.Instance{
		Name:         name,
		Module:       r.Module,
		Version:      newMan.Version,
		Manifest:     newManBytes,
		Phase:        store.PhaseReady,
		Desired:      r.Desired,
		Config:       cfgBytes,
		RightsSHA256: newHash,
		ConsentedAt:  consentedAt,
		DBPassword:   dbPass,
		ProxyKey:     proxyKey,
		Op:           store.OpNone,
		CreatedAt:    r.CreatedAt,
	}
	if err := m.store.ApplyInstanceState(ctx, next, mergedSecrets, now, false); err != nil {
		fail("база ядра", err)
		return
	}

	if m.bus != nil {
		if err := m.bus.Apply(ctx); err != nil {
			fail("права шины", err)
			return
		}
		if err := m.provisionBus(ctx, name, newMan); err != nil {
			fail("потоки и бакет", err)
			return
		}
		if nc, err := m.bus.Core(); err == nil {
			_ = cleanupRemovedConsumers(nc, name, curMan, newMan)
		}
	}

	users, err := m.store.NATSUsers(ctx)
	if err != nil {
		fail("учётка шины", err)
		return
	}
	u, ok := natsconfUser(users, name)
	if !ok {
		fail("учётка шины", errors.New("учётка не найдена"))
		return
	}
	tz, err := m.timezone(ctx)
	if err != nil {
		fail("часовой пояс", err)
		return
	}
	if err := WriteFiles(m.instancesDir, name, m.busURL(), u.Seed, cfgBytes, mergedSecrets, m.pgHost(), dbName, dbPass, proxyKey, tz); err != nil {
		fail("файлы", err)
		return
	}

	comp, err := m.buildComponent(name, newMan, newUser, r.Desired == store.DesiredRunning)
	if err != nil {
		fail("параметры контейнера", err)
		return
	}
	m.pulseMu.Lock()
	m.users[name] = newUser
	m.busSync[name] = true
	m.started[name] = now
	m.pulseMu.Unlock()

	m.sup.Add(comp)
	if err := m.sup.Resume(ctx, compName); err != nil {
		fail("запуск", err)
		return
	}
	m.markGateDirty()
	_ = m.syncGate(ctx)
	m.sup.Record(ctx, compName, system.KindUpdated, curMan.Version+" → "+newMan.Version, nil)
}

func (m *Manager) saveBackupPoint(ctx context.Context, name string, curMan *manifest.Manifest, secrets map[string][]byte) error {
	// A restore may have been acknowledged while pulling the new image.
	r, err := m.store.Instance(ctx, name)
	if err != nil {
		return err
	}
	now := m.now().UTC()
	backupID := newBusULID(now)
	hasDB := curMan.BackupDatabase() && m.pg != nil
	hasVol := curMan.BackupVolume()

	var spheres []string
	if curMan.Data.Access == "service" {
		if sp, err := m.getGateServiceSpheres(ctx, r.Name); err == nil {
			spheres = sp
		}
	}
	if spheres == nil {
		spheres = []string{}
	}
	spheresJSON, _ := json.Marshal(spheres)

	secMap := make(map[string]string, len(secrets))
	for k, v := range secrets {
		secMap[k] = string(v)
	}
	secJSON, _ := json.Marshal(secMap)

	var totalSize int64
	if (hasDB || hasVol) && m.backupsDir != "" {
		workSub := "work-" + strings.ToLower(newBusULID(now))
		workDir := filepath.Join(m.backupsDir, workSub)
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(workDir) }()

		destDir := filepath.Join(m.backupsDir, "updates", r.Name, backupID)
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return err
		}
		cleanupDest := true
		defer func() {
			if cleanupDest {
				_ = os.RemoveAll(destDir)
			}
		}()

		if hasDB {
			if err := m.sup.DumpDatabase(ctx, m.pgHost(), DBName(r.Name), workSub, "db.dump"); err != nil {
				return err
			}
			dst := filepath.Join(destDir, "db.dump")
			if err := moveFile(filepath.Join(workDir, "db.dump"), dst); err != nil {
				return err
			}
			if st, err := os.Stat(dst); err == nil {
				totalSize += st.Size()
			}
		}
		if hasVol {
			if err := m.sup.PackVolume(ctx, m.volumeName(r.Name), workSub, "volume.tar.gz"); err != nil {
				return err
			}
			dst := filepath.Join(destDir, "volume.tar.gz")
			if err := moveFile(filepath.Join(workDir, "volume.tar.gz"), dst); err != nil {
				return err
			}
			if st, err := os.Stat(dst); err == nil {
				totalSize += st.Size()
			}
		}
		cleanupDest = false
	}

	if err := m.store.AddInstanceBackup(ctx, store.InstanceBackup{
		ID:              backupID,
		Instance:        r.Name,
		Module:          r.Module,
		Version:         r.Version,
		Manifest:        r.Manifest,
		Config:          r.Config,
		Secrets:         secJSON,
		RightsSHA256:    r.RightsSHA256,
		ConsentedAt:     r.ConsentedAt,
		ServiceSpheres:  string(spheresJSON),
		HasDB:           hasDB,
		HasVolume:       hasVol,
		PendingRestored: r.PendingRestored,
		SizeBytes:       totalSize,
		CreatedAt:       now,
	}); err != nil {
		return err
	}

	backups, err := m.store.InstanceBackups(ctx, r.Name)
	if err == nil && len(backups) > maxInstanceBackups {
		for _, old := range backups[maxInstanceBackups:] {
			if m.backupsDir != "" {
				_ = os.RemoveAll(filepath.Join(m.backupsDir, "updates", r.Name, old.ID))
			}
			_ = m.store.DeleteInstanceBackup(ctx, old.ID)
		}
	}
	return nil
}

// ListBackups returns saved rollback points of an instance, newest first.
func (m *Manager) ListBackups(ctx context.Context, name string) ([]BackupSummary, error) {
	if _, err := m.store.Instance(ctx, name); errors.Is(err, store.ErrNotFound) {
		return nil, ErrInstanceNotFound
	} else if err != nil {
		return nil, err
	}
	rows, err := m.store.InstanceBackups(ctx, name)
	if err != nil {
		return nil, err
	}
	out := make([]BackupSummary, 0, len(rows))
	for _, b := range rows {
		out = append(out, BackupSummary{
			ID:        b.ID,
			Version:   b.Version,
			HasDB:     b.HasDB,
			HasVolume: b.HasVolume,
			SizeBytes: b.SizeBytes,
			CreatedAt: b.CreatedAt,
		})
	}
	return out, nil
}

// Rollback restores an instance and its data to a saved backup point
// (or the newest one when backupID is empty).
func (m *Manager) Rollback(ctx context.Context, name, backupID string) (Summary, error) {
	if !m.opLock.TryLock() {
		return Summary{}, ErrBusy
	}
	keepLock := false
	defer func() {
		if !keepLock {
			m.opLock.Unlock()
		}
	}()

	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return Summary{}, ErrInstanceNotFound
	}
	if err != nil {
		return Summary{}, err
	}
	if r.Phase != store.PhaseReady {
		return Summary{}, ErrInstalling
	}
	if r.Op != "" {
		return Summary{}, ErrBusy
	}

	var b store.InstanceBackup
	if backupID == "" {
		list, err := m.store.InstanceBackups(ctx, name)
		if err != nil {
			return Summary{}, err
		}
		if len(list) == 0 {
			return Summary{}, ErrBackupNotFound
		}
		b = list[0]
	} else {
		b, err = m.store.InstanceBackup(ctx, name, backupID)
		if errors.Is(err, store.ErrNotFound) {
			return Summary{}, ErrBackupNotFound
		}
		if err != nil {
			return Summary{}, err
		}
	}

	oldMan, err := manifest.Parse(b.Manifest)
	if err != nil {
		return Summary{}, fmt.Errorf("манифест точки отката: %w", err)
	}
	release, err := m.reserveBus(ctx, name, oldMan)
	if err != nil {
		return Summary{}, err
	}
	if err := m.store.SetInstanceOp(ctx, name, store.OpRollingBack); err != nil {
		release()
		return Summary{}, err
	}
	r.Op = store.OpRollingBack

	m.bgMu.Lock()
	bg := m.bgCtx
	m.bgMu.Unlock()
	keepLock = true
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.opLock.Unlock()
		defer release()
		rctx, cancel := context.WithTimeout(bg, installTimeout)
		defer cancel()
		m.rollbackAsync(rctx, r, b, oldMan)
	}()

	sum, _ := m.summaryOf(r)
	return sum, nil
}

func (m *Manager) rollbackAsync(ctx context.Context, r store.Instance, b store.InstanceBackup, oldMan *manifest.Manifest) {
	name := r.Name
	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	compName := componentName(name)
	suspended := false
	fail := func(step string, err error) {
		m.logger.Warn("module rollback failed", "instance", name, "step", step, "err", err)
		_ = m.store.SetInstanceOp(context.WithoutCancel(ctx), name, store.OpNone)
		if suspended {
			_ = m.sup.Resume(context.WithoutCancel(ctx), compName)
		}
		m.sup.Record(context.WithoutCancel(ctx), compName, system.KindUpdateFailed, "откат ("+step+"): "+err.Error(), nil)
	}

	curMan, _ := manifest.Parse(r.Manifest)

	if err := m.sup.EnsureImage(ctx, oldMan.Image); err != nil {
		fail("образ", err)
		return
	}
	rawUser, err := m.docker.ImageUser(ctx, oldMan.Image)
	if err != nil {
		fail("пользователь образа", err)
		return
	}
	oldUser, err := ParseUser(rawUser)
	if err != nil {
		fail("пользователь образа", err)
		return
	}

	if err := m.sup.Suspend(ctx, compName); err != nil {
		fail("остановка", err)
		return
	}
	suspended = true

	now := m.now().UTC()
	backupDir := filepath.Join(m.backupsDir, "updates", name, b.ID)
	dbPass := slices.Clone(r.DBPassword)
	dbName := ""
	if oldMan.Storage.Database {
		dbName = DBName(name)
		if len(dbPass) == 0 {
			dbPass, err = generateDBPassword()
			if err != nil {
				fail("база данных", err)
				return
			}
		}
	}

	if (b.HasDB || b.HasVolume) && m.backupsDir != "" {
		workSub := "work-" + strings.ToLower(newBusULID(now))
		workDir := filepath.Join(m.backupsDir, workSub)
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			fail("рабочий каталог", err)
			return
		}
		defer func() { _ = os.RemoveAll(workDir) }()

		if b.HasDB && m.pg != nil {
			if err := dropDatabase(ctx, m.pg, name); err != nil {
				fail("сброс базы", err)
				return
			}
			if err := ensureDatabase(ctx, m.pg, name, string(dbPass)); err != nil {
				fail("создание базы", err)
				return
			}
			if err := copyFile(filepath.Join(backupDir, "db.dump"), filepath.Join(workDir, "db.dump"), 0o644); err != nil {
				fail("файл дампа", err)
				return
			}
			if err := m.sup.RestoreDatabase(ctx, m.pgHost(), dbName, workSub, "db.dump"); err != nil {
				fail("восстановление базы", err)
				return
			}
		}

		if b.HasVolume {
			if err := copyFile(filepath.Join(backupDir, "volume.tar.gz"), filepath.Join(workDir, "volume.tar.gz"), 0o644); err != nil {
				fail("файл тома", err)
				return
			}
			if err := m.sup.UnpackVolume(ctx, m.volumeName(name), workSub, "volume.tar.gz", m.volumeLabels(name)); err != nil {
				fail("восстановление тома", err)
				return
			}
		}
	}

	var secMap map[string]string
	_ = json.Unmarshal(b.Secrets, &secMap)
	secrets := make(map[string][]byte, len(secMap))
	for k, v := range secMap {
		secrets[k] = []byte(v)
	}

	proxyKey := slices.Clone(r.ProxyKey)
	if oldMan.UI != nil && len(proxyKey) == 0 {
		proxyKey = newProxyKey()
	}
	if len(oldMan.Network.Internet) > 0 {
		if err := m.ensureInternetNetwork(ctx); err != nil {
			fail("сеть интернета", err)
			return
		}
	}

	restored := store.Instance{
		Name:         name,
		Module:       b.Module,
		Version:      b.Version,
		Manifest:     b.Manifest,
		Phase:        store.PhaseReady,
		Desired:      r.Desired,
		Config:       b.Config,
		RightsSHA256: b.RightsSHA256,
		ConsentedAt:  b.ConsentedAt,
		DBPassword:   dbPass,
		ProxyKey:     proxyKey,
		Op:           store.OpNone,
		CreatedAt:    r.CreatedAt,
	}
	if err := m.store.ApplyInstanceState(ctx, restored, secrets, now, b.PendingRestored); err != nil {
		fail("база ядра", err)
		return
	}

	if m.bus != nil {
		if err := m.bus.Apply(ctx); err != nil {
			fail("права шины", err)
			return
		}
		if err := m.provisionBus(ctx, name, oldMan); err != nil {
			fail("потоки и бакет", err)
			return
		}
		if nc, err := m.bus.Core(); err == nil {
			_ = cleanupRemovedConsumers(nc, name, curMan, oldMan)
		}
	}

	users, err := m.store.NATSUsers(ctx)
	if err != nil {
		fail("учётка шины", err)
		return
	}
	u, ok := natsconfUser(users, name)
	if !ok {
		fail("учётка шины", errors.New("учётка не найдена"))
		return
	}
	tz, err := m.timezone(ctx)
	if err != nil {
		fail("часовой пояс", err)
		return
	}
	if err := WriteFiles(m.instancesDir, name, m.busURL(), u.Seed, b.Config, secrets, m.pgHost(), dbName, dbPass, proxyKey, tz); err != nil {
		fail("файлы", err)
		return
	}

	comp, err := m.buildComponent(name, oldMan, oldUser, r.Desired == store.DesiredRunning)
	if err != nil {
		fail("параметры контейнера", err)
		return
	}
	m.pulseMu.Lock()
	m.users[name] = oldUser
	m.busSync[name] = true
	m.started[name] = now
	m.pulseMu.Unlock()

	m.sup.Add(comp)
	if err := m.sup.Resume(ctx, compName); err != nil {
		fail("запуск", err)
		return
	}
	if oldMan.Data.Access == "service" {
		var spheres []string
		_ = json.Unmarshal([]byte(b.ServiceSpheres), &spheres)
		_ = m.syncGate(ctx)
		_ = m.setGateServiceSpheres(ctx, name, spheres)
	} else {
		m.markGateDirty()
		_ = m.syncGate(ctx)
	}
	m.sup.Record(ctx, compName, system.KindRolledBack, oldMan.Version, nil)
}

func (m *Manager) removeBackupsDir(name string) {
	if m.backupsDir != "" {
		_ = os.RemoveAll(filepath.Join(m.backupsDir, "updates", name))
	}
}

func (m *Manager) busURL() string {
	if m.bus == nil {
		return ""
	}
	return m.bus.URL()
}

func natsconfUser(users []store.NATSUser, instance string) (store.NATSUser, bool) {
	target := "mod:" + instance
	for _, u := range users {
		if u.Name == target {
			return u, true
		}
	}
	return store.NATSUser{}, false
}

func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyFile(src, dst, 0o644); err != nil {
		return err
	}
	return os.Remove(src)
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
