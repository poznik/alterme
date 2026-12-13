package gate

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

const (
	// PassTTL is the maximum lifetime of member and service passes.
	PassTTL = 5 * time.Minute
	// PressTTL is the lifetime of button press passes (decision 125).
	PressTTL = 60 * time.Second
	// CanaryTTL is the lifetime of live canary passes.
	CanaryTTL = 60 * time.Second
	// RetireGrace is how long a retiring key stays in JWKS on planned rotation.
	RetireGrace = 10 * time.Minute
	// PassLogRetention is how long pass_log entries are kept.
	PassLogRetention = 90 * 24 * time.Hour
)

// ErrDenied is returned for any pass issuance refusal without leaking details.
var ErrDenied = errors.New("доступ запрещён")

// IssueResult is returned by rpc.gate.v1.pass.issue and pass.service.
type IssueResult struct {
	Pass  string   `json:"pass"`
	Exp   int64    `json:"exp"`
	Read  []string `json:"read"`
	Write []string `json:"write"`
	Acts  []string `json:"acts"`
}

// CanaryOwnerResult records one data owner's result in the latest canary run.
type CanaryOwnerResult struct {
	Instance string `json:"instance"`
	Status   string `json:"status"` // ok | leak | silent
	Message  string `json:"message,omitempty"`
}

// CanarySummary summarizes the latest live canary run.
type CanarySummary struct {
	Status  string              `json:"status"` // idle | ok | leak | silent
	At      string              `json:"at,omitempty"`
	Message string              `json:"message,omitempty"`
	Owners  []CanaryOwnerResult `json:"owners,omitempty"`
}

// StatusSummary is returned by rpc.gate.v1.admin.status and ./api/status.
type StatusSummary struct {
	KID       string        `json:"kid,omitempty"`
	Issued24h int           `json:"issued_24h"`
	Denied24h int           `json:"denied_24h"`
	Canary    CanarySummary `json:"canary"`
}

// Service implements gatekeeper rules, key management, audit logging and canaries.
type Service struct {
	corePublicKey ed25519.PublicKey
	store         *Store
	nc            *nats.Conn
	now           func() time.Time
	logger        *slog.Logger

	mu     sync.Mutex
	canary CanarySummary
}

// NewService creates a gatekeeper Service. nc may be nil in unit tests.
func NewService(st *Store, nc *nats.Conn, logger *slog.Logger, now func() time.Time) *Service {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if now == nil {
		now = time.Now
	}
	return &Service{
		store:  st,
		nc:     nc,
		now:    now,
		logger: logger,
		canary: CanarySummary{Status: "idle", Message: "нечего проверять"},
	}
}

// Store returns the underlying SQLite store.
func (s *Service) Store() *Store { return s.store }

// SetConn attaches a NATS connection (used when connecting asynchronously).
func (s *Service) SetConn(nc *nats.Conn) {
	s.mu.Lock()
	s.nc = nc
	s.mu.Unlock()
}

func (s *Service) conn() *nats.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nc
}

// JWKS returns all currently valid public keys in RFC 8037 format.
func (s *Service) JWKS(ctx context.Context) (JWKS, error) {
	keys, err := s.store.ListKeys(ctx, s.now().UTC())
	if err != nil {
		return JWKS{}, err
	}
	out := make([]JWK, 0, len(keys))
	for _, k := range keys {
		jwk, err := k.PublicJWK()
		if err != nil {
			return JWKS{}, err
		}
		out = append(out, jwk)
	}
	return JWKS{Keys: out}, nil
}

// IssuePass evaluates pass.issue rules from docs/contracts/pass.md and signs a JWT.
func (s *Service) IssuePass(ctx context.Context, source, placeID, memberID string) (IssueResult, error) {
	deny := func(reason string) (IssueResult, error) {
		s.logDenied(ctx, "member", source, memberID, placeID, reason)
		return IssueResult{}, ErrDenied
	}

	inst, err := s.store.Instance(ctx, source)
	if err != nil {
		return deny("неизвестный экземпляр-источник")
	}
	if inst.DataAccess != "pass" {
		return deny("экземпляр не имеет data.access=pass")
	}
	cnf, err := passConfirmation(inst.NKey)
	if err != nil {
		return deny("нет публичного ключа экземпляра")
	}

	place, err := s.store.Place(ctx, placeID)
	if err != nil {
		return deny("место не найдено")
	}
	if place.Assistant != source {
		return deny("место обслуживает другой экземпляр")
	}
	if !slices.Contains(place.Members, memberID) {
		return deny("участник не состоит в месте")
	}

	author, err := s.store.Member(ctx, memberID)
	if err != nil {
		return deny("участник не найден")
	}

	read := append([]string(nil), place.Read...)
	write := intersect(place.Write, author.Write)
	acts := normalizeList(author.Acts)

	return s.signAndAudit(ctx, PassClaims{
		Kind: "member", Bearer: source, Sub: memberID, Place: &placeID, CNF: cnf,
		Read: read, Write: write, Acts: acts,
	}, PassTTL)
}

// IssuePressPass evaluates pass.press rules: the place's channel asks for a pass
// for a member who pressed a button addressed to executor. The pass reads nothing.
func (s *Service) IssuePressPass(ctx context.Context, source, placeID, memberID, executor, act string) (IssueResult, error) {
	deny := func(reason string) (IssueResult, error) {
		s.logDenied(ctx, "press", source, memberID, placeID, reason)
		return IssueResult{}, ErrDenied
	}

	inst, err := s.store.Instance(ctx, source)
	if err != nil {
		return deny("неизвестный экземпляр-источник")
	}
	if !inst.IsChannel {
		return deny("экземпляр не является каналом")
	}
	cnf, err := passConfirmation(inst.NKey)
	if err != nil {
		return deny("нет публичного ключа экземпляра")
	}
	place, err := s.store.Place(ctx, placeID)
	if err != nil {
		return deny("место не найдено")
	}
	if place.Channel != source {
		return deny("место привязано к другому каналу")
	}
	if !slices.Contains(place.Members, memberID) {
		return deny("участник не состоит в месте")
	}
	if executor == source {
		return deny("исполнитель совпадает с каналом")
	}
	if _, err := s.store.Instance(ctx, executor); err != nil {
		return deny("исполнитель не установлен")
	}
	author, err := s.store.Member(ctx, memberID)
	if err != nil {
		return deny("участник не найден")
	}
	acts := []string{}
	if act != "" {
		if !slices.Contains(author.Acts, act) {
			return deny("у участника нет действия")
		}
		acts = []string{act}
	}

	return s.signAndAudit(ctx, PassClaims{
		Kind: "press", Bearer: source, Sub: memberID, Place: &placeID, CNF: cnf,
		Read: []string{}, Write: intersect(place.Write, author.Write), Acts: acts,
		Press: &PassPress{Executor: executor},
	}, PressTTL)
}

// IssueServicePass evaluates pass.service rules and signs a service pass JWT.
func (s *Service) IssueServicePass(ctx context.Context, source string) (IssueResult, error) {
	deny := func(reason string) (IssueResult, error) {
		s.logDenied(ctx, "service", source, "", "", reason)
		return IssueResult{}, ErrDenied
	}

	inst, err := s.store.Instance(ctx, source)
	if err != nil {
		return deny("неизвестный экземпляр-источник")
	}
	if inst.DataAccess != "service" {
		return deny("экземпляр не имеет data.access=service")
	}
	cnf, err := passConfirmation(inst.NKey)
	if err != nil {
		return deny("нет публичного ключа экземпляра")
	}
	spheres, err := s.store.ServiceSpheres(ctx, source)
	if err != nil {
		return IssueResult{}, err
	}
	if len(spheres) == 0 {
		return deny("не выбраны служебные сферы")
	}

	read := normalizeList(spheres)
	write := append([]string(nil), read...)
	return s.signAndAudit(ctx, PassClaims{
		Kind: "service", Bearer: source, Sub: source, CNF: cnf,
		Read: read, Write: write, Acts: []string{},
	}, PassTTL)
}

// IssueCanaryPass issues a canary pass for a single sphere.
func (s *Service) IssueCanaryPass(ctx context.Context, sphere string, ttl time.Duration) (string, string, error) {
	res, jti, err := s.signPass(ctx, PassClaims{
		Kind: "canary", Bearer: "gate", Sub: "gate", Read: []string{sphere},
	}, ttl)
	if err != nil {
		return "", "", err
	}
	if err := s.store.AddPassLog(ctx, PassLogEntry{
		At:     s.now().UTC(),
		Kind:   "canary",
		Source: "gate",
		Result: "issued",
		JTI:    jti,
		Read:   []string{sphere},
		Write:  []string{},
		Acts:   []string{},
	}); err != nil {
		s.logger.Warn("save canary pass log", "err", err)
	}
	return res.Pass, jti, nil
}

// PlacesList returns the places accessible to a channel or assistant instance.
func (s *Service) PlacesList(ctx context.Context, source string) ([]PlaceView, error) {
	inst, err := s.store.Instance(ctx, source)
	if err != nil {
		return nil, ErrDenied
	}
	if inst.DataAccess != "pass" && !inst.IsChannel {
		return nil, ErrDenied
	}
	return s.store.PlacesForInstance(ctx, source)
}

// RouteMember is a member entry in rpc.gate.v1.routes.list.
type RouteMember struct {
	ID    string   `json:"id"`
	Read  []string `json:"read"`
	Write []string `json:"write"`
}

// RouteView is a place entry in rpc.gate.v1.routes.list: no titles, addresses or accounts.
type RouteView struct {
	ID      string        `json:"id"`
	Channel string        `json:"channel"`
	Read    []string      `json:"read"`
	Write   []string      `json:"write"`
	Members []RouteMember `json:"members"`
}

// RoutesList returns every place with the spheres delivery needs to choose a route.
func (s *Service) RoutesList(ctx context.Context, source string) ([]RouteView, error) {
	inst, err := s.store.Instance(ctx, source)
	if err != nil || !inst.IsDelivery {
		return nil, ErrDenied
	}
	places, err := s.store.Places(ctx)
	if err != nil {
		return nil, err
	}
	members, err := s.store.Members(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Member, len(members))
	for _, m := range members {
		byID[m.ID] = m
	}
	out := make([]RouteView, 0, len(places))
	for _, p := range places {
		mv := make([]RouteMember, 0, len(p.Members))
		for _, id := range p.Members {
			m, ok := byID[id]
			if !ok {
				continue
			}
			mv = append(mv, RouteMember{ID: m.ID, Read: normalizeList(m.Read), Write: normalizeList(m.Write)})
		}
		out = append(out, RouteView{
			ID: p.ID, Channel: p.Channel, Read: normalizeList(p.Read), Write: normalizeList(p.Write), Members: mv,
		})
	}
	return out, nil
}

// Status returns key info, 24h counts and the latest canary summary.
func (s *Service) Status(ctx context.Context) (StatusSummary, error) {
	var kid string
	if k, err := s.store.SigningKey(ctx); err == nil {
		kid = k.KID
	}
	issued, denied, err := s.store.PassCountsSince(ctx, s.now().UTC().Add(-24*time.Hour))
	if err != nil {
		return StatusSummary{}, err
	}
	s.mu.Lock()
	canary := s.canary
	s.mu.Unlock()
	return StatusSummary{
		KID:       kid,
		Issued24h: issued,
		Denied24h: denied,
		Canary:    canary,
	}, nil
}

func (s *Service) signAndAudit(ctx context.Context, claims PassClaims, ttl time.Duration) (IssueResult, error) {
	res, jti, err := s.signPass(ctx, claims, ttl)
	if err != nil {
		return IssueResult{}, err
	}
	placeVal := ""
	memberVal := ""
	if claims.Place != nil {
		placeVal = *claims.Place
		memberVal = claims.Sub
	}
	if err := s.store.AddPassLog(ctx, PassLogEntry{
		At:     s.now().UTC(),
		Kind:   claims.Kind,
		Source: claims.Bearer,
		Member: memberVal,
		Place:  placeVal,
		Result: "issued",
		JTI:    jti,
		Read:   claims.Read,
		Write:  claims.Write,
		Acts:   claims.Acts,
	}); err != nil {
		s.logger.Warn("save pass log", "err", err)
	}
	s.publishAudit(ctx, claims.Kind, claims.Bearer, claims.Sub, placeVal, jti, claims.Read, claims.Write, claims.Acts)
	return res, nil
}

func (s *Service) signPass(ctx context.Context, claims PassClaims, ttl time.Duration) (IssueResult, string, error) {
	key, err := s.store.SigningKey(ctx)
	if err != nil {
		return IssueResult{}, "", err
	}
	now := s.now().UTC()
	claims.JTI = NewULID(now)
	claims.IAT = now.Unix()
	claims.EXP = now.Add(ttl).Unix()
	tok, err := SignPass(key.PrivateKey, key.KID, claims)
	if err != nil {
		return IssueResult{}, "", err
	}
	return IssueResult{
		Pass:  tok,
		Exp:   claims.EXP,
		Read:  claims.Read,
		Write: claims.Write,
		Acts:  claims.Acts,
	}, claims.JTI, nil
}

func (s *Service) logDenied(ctx context.Context, kind, source, member, place, reason string) {
	if err := s.store.AddPassLog(ctx, PassLogEntry{
		At:     s.now().UTC(),
		Kind:   kind,
		Source: source,
		Member: member,
		Place:  place,
		Result: "denied",
		Reason: reason,
		Read:   []string{},
		Write:  []string{},
		Acts:   []string{},
	}); err != nil {
		s.logger.Warn("save denied pass log", "err", err)
	}
}

func (s *Service) publishAudit(
	ctx context.Context,
	kind, source, sub, place, jti string,
	read, write, acts []string,
) {
	nc := s.conn()
	if nc == nil || !nc.IsConnected() {
		return
	}
	now := s.now().UTC()
	id := NewULID(now)
	body, _ := json.Marshal(struct {
		JTI    string   `json:"jti"`
		Kind   string   `json:"kind"`
		Source string   `json:"source"`
		Sub    string   `json:"sub"`
		Place  string   `json:"place,omitempty"`
		Read   []string `json:"read"`
		Write  []string `json:"write"`
		Acts   []string `json:"acts"`
	}{
		JTI:    jti,
		Kind:   kind,
		Source: source,
		Sub:    sub,
		Place:  place,
		Read:   read,
		Write:  write,
		Acts:   acts,
	})
	msg := nats.NewMsg("evt.audit.pass.v1.gate")
	msg.Data = body
	msg.Header.Set("ce-specversion", "1.0")
	msg.Header.Set("ce-id", id)
	msg.Header.Set("ce-source", "alterme://gate")
	msg.Header.Set("ce-type", "audit.pass.v1")
	msg.Header.Set("ce-time", now.Format(time.RFC3339Nano))
	msg.Header.Set("content-type", "application/json")
	msg.Header.Set("traceparent", NewTraceparent())
	msg.Header.Set("Nats-Msg-Id", id)

	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		s.logger.Warn("audit jetstream", "err", err)
		return
	}
	if _, err := js.PublishMsg(msg); err != nil {
		s.logger.Warn("audit publish failed", "err", err)
	}
}

func intersect(a, b []string) []string {
	set := make(map[string]bool, len(a))
	for _, x := range a {
		set[x] = true
	}
	var out []string
	seen := map[string]bool{}
	for _, x := range b {
		if set[x] && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sort.Strings(out)
	if out == nil {
		return []string{}
	}
	return out
}

func (s *Service) setCanarySummary(summary CanarySummary) {
	s.mu.Lock()
	s.canary = summary
	s.mu.Unlock()
}

func (s *Service) canarySummary() CanarySummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.canary
}

func (s *Service) LogMismatchRefusal(ctx context.Context, source string) {
	s.logDenied(ctx, "member", source, "", "", fmt.Sprintf("ce-source %q не совпадает с адресом ответа", source))
}
