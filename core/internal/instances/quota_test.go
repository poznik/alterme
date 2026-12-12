package instances

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
)

func emptyBusUsage(context.Context) (busUsage, error) {
	return busUsage{limit: natsconf.FileStoreBytes}, nil
}

func TestJetStreamPlan(t *testing.T) {
	plan := newBusPlan()
	demo, _ := testManifest(t, "many", "storage: {inbox: true}\nprovides:\n  events: [demo.created.v1, audit.release.v1]\n")
	for i := 1; i <= 15; i++ {
		name := fmt.Sprintf("notes-%d", i)
		for range 2 {
			if err := plan.include(name, demo); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(plan) != 19 || plan["DEMO_CREATED_V1"].bytes != 64<<20 || plan["AUDIT_RELEASE_V1"].bytes != 256<<20 {
		t.Fatalf("plan = %v", plan)
	}
	if err := plan.check(busUsage{limit: 4672 << 20}); err != nil {
		t.Fatalf("exact fit: %v", err)
	}
	receiver, _ := testManifest(t, "many", "uses:\n  events: [raw.record.v2, demo.created.v1]\n")
	if err := plan.include("reader", receiver); err != nil {
		t.Fatal(err)
	}
	if len(plan) != 20 || plan["RAW_RECORD_V2"].bytes != 1<<30 {
		t.Fatalf("subscriber without inbox = %v", plan)
	}
}

func TestQuotaRejectsDifferentSubjectsWithSameStreamName(t *testing.T) {
	first, _ := testManifest(t, "many", "uses:\n  events: [audit.foo-bar.v1]\n")
	second, _ := testManifest(t, "many", "uses:\n  events: [audit-foo.bar.v1]\n")
	plan := newBusPlan()
	if err := plan.include("one", first); err != nil {
		t.Fatal(err)
	}
	if err := plan.include("two", second); !errors.Is(err, ErrStreamConflict) {
		t.Fatalf("conflicting manifests: %v", err)
	}
	usage := busUsage{limit: natsconf.FileStoreBytes, existing: map[string][]string{
		"AUDIT_FOO_BAR_V1": {"evt.audit-foo.bar.v1.*"},
	}}
	if err := plan.check(usage); !errors.Is(err, ErrStreamConflict) {
		t.Fatalf("conflicting old stream: %v", err)
	}
}

func TestQuotaDuringNATSReload(t *testing.T) {
	disabled := &jetstream.APIError{Code: 503, ErrorCode: jetstream.JSErrCodeJetStreamNotEnabled}
	for _, tc := range []struct {
		name          string
		first, second error
		calls         int
		want          error
	}{
		{"reload", disabled, nil, 2, nil},
		{"still disabled", disabled, disabled, 2, ErrQuotaUnavailable},
		{"account disabled", jetstream.ErrJetStreamNotEnabledForAccount, nil, 1, ErrQuotaUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, _, _, mod := setupManager(t, "many", "")
			calls := 0
			m.busUsage = func(ctx context.Context) (busUsage, error) {
				calls++
				if calls == 1 {
					return busUsage{}, tc.first
				}
				return busUsage{limit: natsconf.FileStoreBytes}, tc.second
			}
			release, err := m.reserveBus(t.Context(), "demo", mod)
			if release != nil {
				release()
			}
			if !errors.Is(err, tc.want) || calls != tc.calls || len(m.pendingBus) != 0 {
				t.Fatalf("reserveBus: %v, reads: %d, pending: %d", err, calls, len(m.pendingBus))
			}
		})
	}
}

func TestQuotaBeforeInstall(t *testing.T) {
	ctx := t.Context()
	m, _, _, st, mod := setupManager(t, "many", "storage: {inbox: true}\n")
	req := InstallRequest{Module: mod.ID, Version: mod.Version, Name: "demo", RightsSHA256: manifest.RightsHash(manifest.Consent(mod))}
	m.busUsage = func(context.Context) (busUsage, error) {
		return busUsage{}, errors.New("offline")
	}
	if _, err := m.Install(ctx, req); !errors.Is(err, ErrQuotaUnavailable) {
		t.Fatalf("offline: %v", err)
	}
	m.busUsage = func(context.Context) (busUsage, error) {
		return busUsage{limit: 10 << 30, reserved: 10<<30 - 255<<20,
			existing: map[string][]string{manifest.GateStream: manifest.GateSubjects, manifest.DeadLetterStream: {"evt.sys.dead-letter.v1.*"}}}, nil
	}
	if _, err := m.Install(ctx, req); !errors.Is(err, ErrJetStreamQuota) || !strings.Contains(err.Error(), "не хватает 1 МиБ") {
		t.Fatalf("deficit: %v", err)
	}
	if rows, err := st.Instances(ctx); err != nil || len(rows) != 0 || len(m.pendingBus) != 0 {
		t.Fatalf("install left resources: %v, %v", rows, err)
	}
}

func TestQuotaIncludesConcurrentAndInstalledVersions(t *testing.T) {
	ctx := t.Context()
	m, _, _, _, mod := setupManager(t, "many", "storage: {inbox: true}\n")
	m.busUsage = func(context.Context) (busUsage, error) {
		return busUsage{limit: natsconf.AuditBytes + natsconf.DeadLetterBytes + natsconf.InboxBytes}, nil
	}
	req := InstallRequest{Module: mod.ID, Version: mod.Version, Name: "other", RightsSHA256: manifest.RightsHash(manifest.Consent(mod))}
	release, err := m.reserveBus(ctx, "pending", mod)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(ctx, req); !errors.Is(err, ErrJetStreamQuota) {
		t.Fatalf("reservation not counted: %v", err)
	}
	release()
	if _, err := m.Install(ctx, req); err != nil {
		t.Fatal(err)
	}
	m.Wait()
	req.Name = "next"
	if _, err := m.Install(ctx, req); !errors.Is(err, ErrJetStreamQuota) {
		t.Fatalf("installed instance not counted on fresh bus: %v", err)
	}
}
