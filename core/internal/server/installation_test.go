package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/instances"
	"github.com/poznik/alterme/core/internal/store"
)

type fakeInstallation struct{ tz string }

func (f *fakeInstallation) Installation(context.Context) (instances.Installation, error) {
	return instances.Installation{Timezone: f.tz, Effective: instances.EffectiveTimezone(f.tz), Default: "UTC"}, nil
}

func (f *fakeInstallation) SetTimezone(_ context.Context, tz string) (instances.TimezoneResult, error) {
	if tz != "" {
		if err := instances.ValidateTimezone(tz); err != nil {
			return instances.TimezoneResult{}, err
		}
	}
	f.tz = tz
	return instances.TimezoneResult{Restarted: []string{"demo"}, Pending: []string{}}, nil
}

func TestInstallationTimezoneAPI(t *testing.T) {
	t.Setenv("TZ", "")
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cheap := auth.Params{Memory: 1024, Time: 1, Threads: 1}
	svc := auth.NewService(st, auth.Config{PasswordParams: cheap, SnapshotParams: cheap})
	inst := &fakeInstallation{}
	srv := httptest.NewTLSServer(New(Config{
		Version: "1.0", StartedAt: time.Now(), Auth: svc, Limiter: auth.NewLimiter(time.Now), Installation: inst,
	}))
	t.Cleanup(srv.Close)
	e := &env{srv: srv, auth: svc, t: t}
	anon := e.client()
	if r := e.do(anon, "GET", "/api/installation", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("anonymous read = %d", r.status)
	}
	c := e.client()
	e.register(c)

	if r := e.do(c, "GET", "/api/installation", nil); r.status != http.StatusOK || r.body["effective"] != "UTC" || r.body["timezone"] != "" {
		t.Fatalf("get = %d %s", r.status, r.raw)
	}
	if r := e.do(c, "PUT", "/api/installation", map[string]string{"timezone": "+03:00"}); r.status != http.StatusBadRequest {
		t.Fatalf("offset = %d %s", r.status, r.raw)
	}
	r := e.do(c, "PUT", "/api/installation", map[string]string{"timezone": "Europe/Berlin"})
	if r.status != http.StatusOK || r.body["effective"] != "Europe/Berlin" || len(r.body["restarted"].([]any)) != 1 {
		t.Fatalf("set = %d %s", r.status, r.raw)
	}
}
