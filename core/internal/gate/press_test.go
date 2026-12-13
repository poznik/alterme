package gate

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestIssuePressPassAndRoutes(t *testing.T) {
	svc, now := openTestService(t)
	ctx := context.Background()
	st := svc.Store()
	channelKey := fixtureUserNKey(t, 0x51)

	if err := st.SyncInstances(ctx, []InstanceInfo{
		{Name: "tg", IsChannel: true, DataAccess: "none", Running: true, NKey: channelKey},
		{Name: "tg-other", IsChannel: true, DataAccess: "none", Running: true, NKey: fixtureUserNKey(t, 0x52)},
		{Name: "assistant", DataAccess: "pass", Running: true, NKey: fixtureUserNKey(t, 0x53)},
		{Name: "knowledge", DataAccess: "service", DataOwner: true, Running: true},
		{Name: "delivery", IsDelivery: true, DataAccess: "none", Running: true},
	}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateMember(ctx, Member{
		ID: "m_owner", Name: "Алиса",
		Read: []string{"family", "personal", "work"}, Write: []string{"family", "work"},
		Acts:     []string{"calendar.write"},
		Accounts: []MemberAccount{{Channel: "tg", Account: "1001"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateMember(ctx, Member{
		ID: "m_bob", Name: "Боб", Read: []string{"family"}, Write: []string{},
		Accounts: []MemberAccount{{Channel: "tg", Account: "1002"}},
	}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateMember(ctx, Member{ID: "m_guest", Name: "Гость", Read: []string{"family"}}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePlace(ctx, Place{
		ID: "pl_family", Title: "Семья", Channel: "tg", Address: "chat:42", Assistant: "assistant",
		Write: []string{"family", "personal"}, Members: []string{"m_owner", "m_bob"},
	}, *now); err != nil {
		t.Fatal(err)
	}

	res, err := svc.IssuePressPass(ctx, "tg", "pl_family", "m_owner", "knowledge", "")
	if err != nil {
		t.Fatalf("press pass: %v", err)
	}
	claims := readPassClaims(t, res.Pass)
	if claims.Kind != "press" || claims.Bearer != "tg" || claims.Sub != "m_owner" ||
		claims.Place == nil || *claims.Place != "pl_family" ||
		claims.Press == nil || claims.Press.Executor != "knowledge" {
		t.Fatalf("unexpected press claims: %+v", claims)
	}
	if len(claims.Read) != 0 || !slices.Equal(claims.Write, []string{"family"}) || len(claims.Acts) != 0 {
		t.Fatalf("press pass rights: read=%v write=%v acts=%v", claims.Read, claims.Write, claims.Acts)
	}
	if got := time.Duration(claims.EXP-claims.IAT) * time.Second; got != PressTTL {
		t.Fatalf("press pass lifetime %v", got)
	}
	cnf, _ := passConfirmation(channelKey)
	if claims.CNF == nil || *claims.CNF != *cnf {
		t.Fatal("press pass is not bound to the channel key")
	}
	payload := strings.Split(res.Pass, ".")[1]
	if strings.Contains(payload, "\"read\":null") {
		t.Fatal("read must be an empty list")
	}

	withAct, err := svc.IssuePressPass(ctx, "tg", "pl_family", "m_owner", "knowledge", "calendar.write")
	if err != nil || !slices.Equal(readPassClaims(t, withAct.Pass).Acts, []string{"calendar.write"}) {
		t.Fatalf("press pass with act: %v", err)
	}

	denied := []struct {
		name, source, place, member, executor, act string
	}{
		{"foreign channel", "tg-other", "pl_family", "m_owner", "knowledge", ""},
		{"assistant asks", "assistant", "pl_family", "m_owner", "knowledge", ""},
		{"not a member", "tg", "pl_family", "m_guest", "knowledge", ""},
		{"unknown place", "tg", "pl_none", "m_owner", "knowledge", ""},
		{"unknown executor", "tg", "pl_family", "m_owner", "ghost", ""},
		{"channel as executor", "tg", "pl_family", "m_owner", "tg", ""},
		{"act not granted", "tg", "pl_family", "m_bob", "knowledge", "calendar.write"},
	}
	for _, tc := range denied {
		if _, err := svc.IssuePressPass(ctx, tc.source, tc.place, tc.member, tc.executor, tc.act); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: expected ErrDenied, got %v", tc.name, err)
		}
	}
	logs, err := st.PassLogs(ctx, "", "denied", 0, 50)
	if err != nil || len(logs) != len(denied) || logs[0].Kind != "press" {
		t.Fatalf("denied press passes are not logged: %d %v", len(logs), err)
	}

	routes, err := svc.RoutesList(ctx, "delivery")
	if err != nil || len(routes) != 1 {
		t.Fatalf("routes: %+v %v", routes, err)
	}
	r := routes[0]
	if r.ID != "pl_family" || r.Channel != "tg" || !slices.Equal(r.Read, []string{"family"}) ||
		!slices.Equal(r.Write, []string{"family", "personal"}) || len(r.Members) != 2 {
		t.Fatalf("unexpected route: %+v", r)
	}
	body, _ := json.Marshal(routes)
	for _, secret := range []string{"1001", "1002", "chat:42", "Семья", "Алиса"} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("routes.list leaks %q: %s", secret, body)
		}
	}
	for _, source := range []string{"tg", "assistant", "knowledge", "ghost"} {
		if _, err := svc.RoutesList(ctx, source); !errors.Is(err, ErrDenied) {
			t.Errorf("routes.list for %s: expected ErrDenied, got %v", source, err)
		}
	}
}
