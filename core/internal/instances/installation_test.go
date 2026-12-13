package instances

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/poznik/alterme/core/internal/manifest"
)

func TestValidateTimezone(t *testing.T) {
	for _, ok := range []string{"UTC", "Europe/Berlin", "America/New_York", "Asia/Kolkata", "Etc/GMT+3"} {
		if err := ValidateTimezone(ok); err != nil {
			t.Errorf("%s rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Local", "+03:00", "-05:00", "GMT+3:00", "Europe/Nowhere", "../etc/passwd", "Europe Berlin"} {
		if err := ValidateTimezone(bad); !errors.Is(err, ErrBadTimezone) {
			t.Errorf("%q accepted", bad)
		}
	}
	t.Setenv("TZ", "Asia/Tokyo")
	if got := EffectiveTimezone(""); got != "Asia/Tokyo" {
		t.Fatalf("default from TZ: %s", got)
	}
	if got := EffectiveTimezone("Europe/Berlin"); got != "Europe/Berlin" {
		t.Fatalf("stored value: %s", got)
	}
	t.Setenv("TZ", "+03:00")
	if got := EffectiveTimezone(""); got != DefaultTimezone {
		t.Fatalf("bad TZ must fall back to UTC: %s", got)
	}
}

func TestSetTimezoneRewritesInstanceFiles(t *testing.T) {
	t.Setenv("TZ", "")
	ctx := t.Context()
	m, d, _, st, mod := setupManager(t, "many", "")
	if _, err := m.Install(ctx, InstallRequest{
		Module: mod.ID, Version: mod.Version, Name: "demo",
		RightsSHA256: manifest.RightsHash(manifest.Consent(mod)),
	}); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(InstanceDir(m.instancesDir, "demo"), "installation.json"))
		if err != nil {
			t.Fatal(err)
		}
		var f struct {
			Timezone string `json:"timezone"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatal(err)
		}
		return f.Timezone
	}
	if got := read(); got != "UTC" {
		t.Fatalf("installed with %q, want UTC", got)
	}

	restarts := d.restarts
	res, err := m.SetTimezone(ctx, "Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	// The fake bus has no responder, so the running module is restarted.
	if read() != "Europe/Berlin" || !slices.Equal(res.Restarted, []string{"demo"}) || d.restarts != restarts+1 {
		t.Fatalf("set timezone: file=%s result=%+v restarts=%d", read(), res, d.restarts)
	}
	if stored, _ := st.Timezone(ctx); stored != "Europe/Berlin" {
		t.Fatalf("stored %q", stored)
	}

	if _, err := m.SetTimezone(ctx, "+03:00"); !errors.Is(err, ErrBadTimezone) {
		t.Fatalf("offset accepted: %v", err)
	}
	if read() != "Europe/Berlin" {
		t.Fatal("rejected value changed the file")
	}

	if err := m.StopInstance(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	restarts = d.restarts
	res, err = m.SetTimezone(ctx, "")
	if err != nil || len(res.Restarted) != 0 || len(res.Pending) != 0 || d.restarts != restarts {
		t.Fatalf("reset while stopped: %+v %v", res, err)
	}
	if read() != "UTC" {
		t.Fatalf("reset file: %s", read())
	}
	view, err := m.Installation(ctx)
	if err != nil || view.Timezone != "" || view.Effective != "UTC" || view.Default != "UTC" {
		t.Fatalf("installation view: %+v %v", view, err)
	}
	if err := m.StartInstance(ctx, "demo"); err != nil || read() != "UTC" {
		t.Fatalf("start rewrites files: %v", err)
	}
}
