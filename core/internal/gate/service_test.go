package gate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func openTestService(t *testing.T) (*Service, *time.Time) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "gate.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Unix(1765346400, 0).UTC()
	if _, err := st.EnsureKey(ctx, now); err != nil {
		t.Fatal(err)
	}
	return NewService(st, nil, nil, func() time.Time { return now }), &now
}

func TestIssuePassRulesAndAudit(t *testing.T) {
	svc, now := openTestService(t)
	ctx := context.Background()
	st := svc.Store()
	memberKey, serviceKey := fixtureUserNKey(t, 0x43), fixtureUserNKey(t, 0x44)

	instances := []InstanceInfo{
		{Name: "tg", IsChannel: true, DataAccess: "none", Running: true},
		{Name: "assistant", DataAccess: "pass", Running: true, NKey: memberKey},
		{Name: "other-assistant", DataAccess: "pass", Running: true, NKey: fixtureUserNKey(t, 0x45)},
		{Name: "summary", DataAccess: "service", Running: true, NKey: serviceKey},
		{Name: "raw", DataAccess: "none", DataOwner: true, Running: true},
	}
	if err := st.SyncInstances(ctx, instances, *now); err != nil {
		t.Fatal(err)
	}

	if _, err := st.CreateSphere(ctx, "kids", "Дети", *now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateMember(ctx, Member{
		ID:       "m_owner",
		Name:     "Алиса",
		Read:     []string{"work", "personal", "family"},
		Write:    []string{"work", "personal", "family"},
		Acts:     []string{"calendar.write"},
		Accounts: []MemberAccount{{Channel: "tg", Account: "1001"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateMember(ctx, Member{
		ID:       "m_bob",
		Name:     "Боб",
		Read:     []string{"family", "kids"},
		Write:    []string{"family"},
		Acts:     []string{},
		Accounts: []MemberAccount{{Channel: "tg", Account: "1002"}},
	}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePlace(ctx, Place{
		ID:        "pl_family",
		Title:     "Семья",
		Channel:   "tg",
		Address:   "chat:42",
		Assistant: "assistant",
		Write:     []string{"family", "work"},
		Members:   []string{"m_owner", "m_bob"},
	}, *now); err != nil {
		t.Fatal(err)
	}

	// Owner asks in family group: read = intersection(Alice, Bob) = [family],
	// write = place([family, work]) ∩ Alice([work, personal, family]) = [family, work],
	// acts = [calendar.write].
	res, err := svc.IssuePass(ctx, "assistant", "pl_family", "m_owner")
	if err != nil {
		t.Fatalf("issue owner: %v", err)
	}
	if !slices.Equal(res.Read, []string{"family"}) || !slices.Equal(res.Write, []string{"family", "work"}) || !slices.Equal(res.Acts, []string{"calendar.write"}) {
		t.Fatalf("unexpected pass rights: %+v", res)
	}
	memberCNF, _ := passConfirmation(memberKey)
	if claims := readPassClaims(t, res.Pass); claims.CNF == nil || *claims.CNF != *memberCNF {
		t.Fatal("member pass is not bound to the cached caller NKey")
	}

	// Wrong assistant -> denied, recorded in pass_log.
	if _, err := svc.IssuePass(ctx, "other-assistant", "pl_family", "m_owner"); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for foreign assistant, got %v", err)
	}
	// Non-member -> denied.
	if _, err := st.CreateMember(ctx, Member{ID: "m_guest", Name: "Гость", Read: []string{"family"}}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.IssuePass(ctx, "assistant", "pl_family", "m_guest"); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for non-member, got %v", err)
	}
	// Wrong data.access -> denied.
	if _, err := svc.IssuePass(ctx, "summary", "pl_family", "m_owner"); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for service instance, got %v", err)
	}

	// Service pass without selected spheres -> denied.
	if _, err := svc.IssueServicePass(ctx, "summary"); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied without service spheres, got %v", err)
	}
	if err := st.SetServiceSpheres(ctx, "summary", []string{"work"}); err != nil {
		t.Fatal(err)
	}
	sres, err := svc.IssueServicePass(ctx, "summary")
	if err != nil {
		t.Fatalf("service pass: %v", err)
	}
	if !slices.Equal(sres.Read, []string{"work"}) || !slices.Equal(sres.Write, []string{"work"}) || len(sres.Acts) != 0 {
		t.Fatalf("unexpected service pass: %+v", sres)
	}
	serviceCNF, _ := passConfirmation(serviceKey)
	if claims := readPassClaims(t, sres.Pass); claims.CNF == nil || *claims.CNF != *serviceCNF {
		t.Fatal("service pass is not bound to the cached caller NKey")
	}

	// PlacesList filters by caller and scopes member accounts to the place's channel.
	places, err := svc.PlacesList(ctx, "assistant")
	if err != nil || len(places) != 1 || !slices.Equal(places[0].Read, []string{"family"}) {
		t.Fatalf("places list: %+v err=%v", places, err)
	}
	if _, err := svc.PlacesList(ctx, "summary"); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied on places.list for summary, got %v", err)
	}

	issued, denied, err := st.PassCountsSince(ctx, now.Add(-time.Hour))
	if err != nil || issued != 2 || denied != 4 {
		t.Fatalf("counts: issued=%d denied=%d err=%v", issued, denied, err)
	}

	for i := range instances {
		instances[i].NKey = ""
	}
	if err := st.SyncInstances(ctx, instances, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.IssuePass(ctx, "assistant", "pl_family", "m_owner"); !errors.Is(err, ErrDenied) {
		t.Fatalf("member pass without a cached key: %v", err)
	}
	if _, err := svc.IssueServicePass(ctx, "summary"); !errors.Is(err, ErrDenied) {
		t.Fatalf("service pass without a cached key: %v", err)
	}
	canary, _, err := svc.IssueCanaryPass(ctx, "family", CanaryTTL)
	if err != nil {
		t.Fatal(err)
	}
	if claims := readPassClaims(t, canary); claims.Kind != "canary" || claims.Bearer != "gate" || claims.CNF != nil {
		t.Fatalf("unexpected canary claims: %+v", claims)
	}
}

func readPassClaims(t *testing.T, tok string) PassClaims {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatal("invalid JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims PassClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestKeyRotationAndSphereProtectionAndSync(t *testing.T) {
	svc, now := openTestService(t)
	ctx := context.Background()
	st := svc.Store()

	k1, err := st.SigningKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Planned rotation keeps old key for 10 minutes.
	k2, err := st.RotateKey(ctx, false, *now, RetireGrace)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := svc.JWKS(ctx)
	if err != nil || len(jwks.Keys) != 2 {
		t.Fatalf("expected 2 keys during planned rotation: %+v err=%v", jwks, err)
	}
	*now = now.Add(11 * time.Minute)
	jwks, err = svc.JWKS(ctx)
	if err != nil || len(jwks.Keys) != 1 || jwks.Keys[0].Kid != k2.KID {
		t.Fatalf("expected only k2 after grace: %+v err=%v", jwks, err)
	}
	// Urgent rotation drops previous key immediately.
	k3, err := st.RotateKey(ctx, true, *now, RetireGrace)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err = svc.JWKS(ctx)
	if err != nil || len(jwks.Keys) != 1 || jwks.Keys[0].Kid != k3.KID || k3.KID == k1.KID {
		t.Fatalf("expected only k3 after urgent rotation: %+v err=%v", jwks, err)
	}

	// Sphere in use by m_owner cannot be deleted; owner cannot be deleted.
	err = st.DeleteSphere(ctx, "work")
	var inUse *SphereInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected SphereInUseError, got %v", err)
	}
	if err := st.DeleteMember(ctx, "m_owner"); !errors.Is(err, ErrOwnerProtected) {
		t.Fatalf("expected ErrOwnerProtected, got %v", err)
	}

	// SyncInstances removes channel places and clears removed assistants without dropping places.
	if err := st.SyncInstances(ctx, []InstanceInfo{
		{Name: "tg1", IsChannel: true, DataAccess: "none", Running: true},
		{Name: "tg2", IsChannel: true, DataAccess: "none", Running: true},
		{Name: "bot1", DataAccess: "pass", Running: true},
		{Name: "svc1", DataAccess: "service", Running: true},
	}, *now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetServiceSpheres(ctx, "svc1", []string{"work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePlace(ctx, Place{ID: "pl_1", Title: "P1", Channel: "tg1", Address: "1", Assistant: "bot1", Members: []string{"m_owner"}}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePlace(ctx, Place{ID: "pl_2", Title: "P2", Channel: "tg2", Address: "2", Assistant: "bot1", Members: []string{"m_owner"}}, *now); err != nil {
		t.Fatal(err)
	}
	if err := st.SyncInstances(ctx, []InstanceInfo{
		{Name: "tg2", IsChannel: true, DataAccess: "none", Running: true},
	}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Place(ctx, "pl_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected pl_1 removed with channel tg1, got %v", err)
	}
	p2, err := st.Place(ctx, "pl_2")
	if err != nil || p2.Assistant != "" {
		t.Fatalf("expected pl_2 preserved without assistant, got %+v err=%v", p2, err)
	}
	if spheres, err := st.ServiceSpheres(ctx, "svc1"); err != nil || len(spheres) != 0 {
		t.Fatalf("expected svc1 spheres cleared, got %v err=%v", spheres, err)
	}
}
