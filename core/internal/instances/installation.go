package instances

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	// The distroless image may lack zoneinfo: embed the IANA database.
	_ "time/tzdata"

	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

// DefaultTimezone is used when neither the owner nor the core container set one.
const DefaultTimezone = "UTC"

// ErrBadTimezone rejects anything but an IANA zone name (decision 119).
var ErrBadTimezone = errors.New("нужно имя часового пояса IANA, например Europe/Berlin")

// ValidateTimezone accepts IANA names only: offsets ignore daylight saving time.
func ValidateTimezone(name string) error {
	if name == "" || name == "Local" || len(name) > 64 ||
		strings.ContainsAny(name, " :\\") || strings.HasPrefix(name, "+") || strings.HasPrefix(name, "-") {
		return ErrBadTimezone
	}
	if _, err := time.LoadLocation(name); err != nil {
		return ErrBadTimezone
	}
	return nil
}

// EffectiveTimezone resolves a stored value: the owner's choice, else the core
// container's TZ, else UTC.
func EffectiveTimezone(stored string) string {
	if stored != "" && ValidateTimezone(stored) == nil {
		return stored
	}
	if env := os.Getenv("TZ"); ValidateTimezone(env) == nil {
		return env
	}
	return DefaultTimezone
}

type installationFile struct {
	Timezone string `json:"timezone"`
}

// WriteInstallationFile writes /run/alterme/installation.json of an instance.
func WriteInstallationFile(root, name, timezone string) error {
	if root == "" {
		return nil
	}
	body, err := json.Marshal(installationFile{Timezone: EffectiveTimezone(timezone)})
	if err != nil {
		return err
	}
	dir := InstanceDir(root, name)
	if err := ensureDir(dir, 0o755); err != nil {
		return err
	}
	return writeReadOnly(filepath.Join(dir, "installation.json"), body)
}

// Installation describes the installation-wide settings for the owner.
type Installation struct {
	Timezone  string `json:"timezone"`  // stored value, empty for the default
	Effective string `json:"effective"` // what modules receive
	Default   string `json:"default"`   // what an empty value means
}

// Installation returns the installation-wide settings.
func (m *Manager) Installation(ctx context.Context) (Installation, error) {
	tz, err := m.store.Timezone(ctx)
	if err != nil {
		return Installation{}, err
	}
	return Installation{Timezone: tz, Effective: EffectiveTimezone(tz), Default: EffectiveTimezone("")}, nil
}

func (m *Manager) timezone(ctx context.Context) (string, error) {
	tz, err := m.store.Timezone(ctx)
	if err != nil {
		return "", err
	}
	return EffectiveTimezone(tz), nil
}

// TimezoneResult says which modules took the new timezone and how.
type TimezoneResult struct {
	Restarted []string `json:"restarted"`
	Pending   []string `json:"pending"` // not notified now: they read the file on next start
}

// SetTimezone saves the installation timezone, rewrites installation.json of
// every instance and notifies running ones on sys.<name>.config.changed.
func (m *Manager) SetTimezone(ctx context.Context, tz string) (TimezoneResult, error) {
	res := TimezoneResult{Restarted: []string{}, Pending: []string{}}
	if tz != "" {
		if err := ValidateTimezone(tz); err != nil {
			return res, err
		}
	}
	if err := m.store.SetTimezone(ctx, tz); err != nil {
		return res, err
	}
	effective := EffectiveTimezone(tz)
	list, err := m.store.Instances(ctx)
	if err != nil {
		return res, err
	}
	for _, r := range list {
		restarted, notified, err := m.applyTimezone(ctx, r.Name, effective)
		if err != nil {
			return res, fmt.Errorf("%s: %w", r.Name, err)
		}
		if restarted {
			res.Restarted = append(res.Restarted, r.Name)
		} else if !notified {
			res.Pending = append(res.Pending, r.Name)
		}
	}
	return res, nil
}

func (m *Manager) applyTimezone(ctx context.Context, name, tz string) (restarted, notified bool, err error) {
	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	if err := WriteInstallationFile(m.instancesDir, name, tz); err != nil {
		return false, false, err
	}
	if r.Phase != store.PhaseReady || r.Op != "" {
		return false, false, nil
	}
	running, err := m.settingsTargetRunning(r)
	if errors.Is(err, ErrBusy) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !running {
		return false, true, nil
	}
	restarted, err = m.notifyConfigChanged(ctx, name, "применён часовой пояс установки")
	return restarted, true, err
}

// notifyConfigChanged asks a running module to reread its files and restarts it
// when it cannot.
func (m *Manager) notifyConfigChanged(ctx context.Context, name, what string) (bool, error) {
	needRestart := true
	if nc, err := m.bus.Core(); err == nil && nc.IsConnected() {
		rctx, cancel := context.WithTimeout(ctx, configTimeout)
		reply, rerr := nc.RequestWithContext(rctx, "sys."+name+".config.changed", []byte("{}"))
		cancel()
		if rerr == nil {
			status := reply.Header.Get("alter-status")
			var ans struct {
				Restart bool `json:"restart"`
			}
			if (status == "" || status == "ok") && json.Unmarshal(reply.Data, &ans) == nil && !ans.Restart {
				needRestart = false
			}
		}
	}
	if needRestart {
		if err := m.sup.Restart(ctx, componentName(name), system.KindConfigApplied, what+" с перезапуском"); err != nil {
			return true, err
		}
		m.pulseMu.Lock()
		m.started[name] = m.now().UTC()
		m.pulseMu.Unlock()
		return true, nil
	}
	m.sup.Record(ctx, componentName(name), system.KindConfigApplied, what+" без перезапуска", nil)
	return false, nil
}
