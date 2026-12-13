package gate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

const sourcePrefix = "alterme://"

// ServeBus subscribes to all gate.v1 RPC subjects (queue group gate.v1 + direct .gate).
func (s *Service) ServeBus(ctx context.Context, nc *nats.Conn) ([]*nats.Subscription, error) {
	s.SetConn(nc)
	handlers := map[string]func(context.Context, string, []byte) (any, string, error){
		"keys":                 s.handleKeys,
		"pass.issue":           s.handlePassIssue,
		"pass.service":         s.handlePassService,
		"pass.press":           s.handlePassPress,
		"places.list":          s.handlePlacesList,
		"routes.list":          s.handleRoutesList,
		"admin.sync-instances": s.handleAdminSync,
		"admin.spheres":        s.handleAdminSpheres,
		"admin.service-get":    s.handleAdminServiceGet,
		"admin.service-set":    s.handleAdminServiceSet,
		"admin.instance-usage": s.handleAdminInstanceUsage,
		"admin.status":         s.handleAdminStatus,
	}
	var subs []*nats.Subscription
	cleanup := func() {
		for _, sub := range subs {
			_ = sub.Unsubscribe()
		}
	}
	for method, fn := range handlers {
		base := "rpc.gate.v1." + method
		cb := s.wrapRPC(ctx, method, fn)
		qsub, err := nc.QueueSubscribe(base, "gate.v1", cb)
		if err != nil {
			cleanup()
			return nil, err
		}
		subs = append(subs, qsub)
		dsub, err := nc.Subscribe(base+".gate", cb)
		if err != nil {
			cleanup()
			return nil, err
		}
		subs = append(subs, dsub)
	}
	if err := nc.Flush(); err != nil {
		cleanup()
		return nil, err
	}
	return subs, nil
}

func (s *Service) wrapRPC(ctx context.Context, method string, fn func(context.Context, string, []byte) (any, string, error)) nats.MsgHandler {
	return func(msg *nats.Msg) {
		if msg.Reply == "" {
			return
		}
		source, trace, ok := s.verifyEnvelope(ctx, msg)
		if !ok {
			return
		}
		if strings.HasPrefix(method, "admin.") && source != "core" {
			s.replyError(msg, trace, "denied", "Доступ запрещён.")
			return
		}
		// NATS grants dynamic reply permissions, so the publish ACL and a
		// sender-supplied inbox are insufficient to authenticate mutations.
		if (method == "admin.sync-instances" || method == "admin.service-set") &&
			(msg.Header.Get("ce-type") != "gate."+method+".v1" || !s.verifyCoreSyncMessage(msg, "")) {
			s.replyError(msg, trace, "denied", "Доступ запрещён.")
			return
		}
		res, status, err := fn(ctx, source, msg.Data)
		if err != nil {
			if status == "" {
				status = "internal"
			}
			s.replyError(msg, trace, status, err.Error())
			return
		}
		s.replyOK(msg, trace, method, res)
	}
}

func (s *Service) verifyEnvelope(ctx context.Context, msg *nats.Msg) (source, trace string, ok bool) {
	trace = msg.Header.Get("traceparent")
	if trace == "" {
		trace = NewTraceparent()
	}
	if msg.Header.Get("ce-specversion") != "1.0" || msg.Header.Get("ce-id") == "" {
		s.replyError(msg, trace, "bad_request", "Некорректный конверт.")
		return "", trace, false
	}
	rawSource := msg.Header.Get("ce-source")
	inst, cut := strings.CutPrefix(rawSource, sourcePrefix)
	if !cut || inst == "" || strings.Contains(inst, "/") {
		s.replyError(msg, trace, "bad_request", "Некорректный ce-source.")
		return "", trace, false
	}
	// Decision 85: ce-source must match the reply inbox prefix _INBOX.<source>.
	if !strings.HasPrefix(msg.Reply, "_INBOX."+inst+".") {
		s.LogMismatchRefusal(ctx, inst)
		return "", trace, false
	}
	return inst, trace, true
}

func (s *Service) replyOK(msg *nats.Msg, trace, method string, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		s.replyError(msg, trace, "internal", "Ошибка кодирования ответа.")
		return
	}
	s.sendReply(msg.Reply, trace, "ok", "gate."+method+".reply.v1", data)
}

func (s *Service) replyError(msg *nats.Msg, trace, status, message string) {
	data, _ := json.Marshal(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{
		Code:    status,
		Message: message,
	})
	s.sendReply(msg.Reply, trace, status, "gate.error.v1", data)
}

func (s *Service) sendReply(replyTo, trace, status, msgType string, data []byte) {
	nc := s.conn()
	if nc == nil {
		return
	}
	now := s.now().UTC()
	out := nats.NewMsg(replyTo)
	out.Data = data
	out.Header.Set("alter-status", status)
	out.Header.Set("ce-specversion", "1.0")
	out.Header.Set("ce-id", NewULID(now))
	out.Header.Set("ce-source", "alterme://gate")
	out.Header.Set("ce-type", msgType)
	out.Header.Set("ce-time", now.Format(time.RFC3339Nano))
	out.Header.Set("content-type", "application/json")
	out.Header.Set("traceparent", trace)
	_ = nc.PublishMsg(out)
}

func (s *Service) handleKeys(ctx context.Context, _ string, _ []byte) (any, string, error) {
	jwks, err := s.JWKS(ctx)
	return jwks, "internal", err
}

func (s *Service) handlePassIssue(ctx context.Context, source string, data []byte) (any, string, error) {
	var req struct {
		Place  string `json:"place"`
		Member string `json:"member"`
	}
	if err := json.Unmarshal(data, &req); err != nil || req.Place == "" || req.Member == "" {
		return nil, "bad_request", errors.New("нужны place и member")
	}
	res, err := s.IssuePass(ctx, source, req.Place, req.Member)
	if errors.Is(err, ErrDenied) {
		return nil, "denied", err
	}
	return res, "internal", err
}

func (s *Service) handlePassService(ctx context.Context, source string, _ []byte) (any, string, error) {
	res, err := s.IssueServicePass(ctx, source)
	if errors.Is(err, ErrDenied) {
		return nil, "denied", err
	}
	return res, "internal", err
}

func (s *Service) handlePassPress(ctx context.Context, source string, data []byte) (any, string, error) {
	var req struct {
		Place    string `json:"place"`
		Member   string `json:"member"`
		Executor string `json:"executor"`
		Act      string `json:"act"`
	}
	if err := json.Unmarshal(data, &req); err != nil || req.Place == "" || req.Member == "" || req.Executor == "" {
		return nil, "bad_request", errors.New("нужны place, member и executor")
	}
	res, err := s.IssuePressPass(ctx, source, req.Place, req.Member, req.Executor, req.Act)
	if errors.Is(err, ErrDenied) {
		return nil, "denied", err
	}
	if err != nil {
		return nil, "internal", err
	}
	return struct {
		Pass string `json:"pass"`
		Exp  int64  `json:"exp"`
	}{Pass: res.Pass, Exp: res.Exp}, "", nil
}

func (s *Service) handleRoutesList(ctx context.Context, source string, _ []byte) (any, string, error) {
	routes, err := s.RoutesList(ctx, source)
	if errors.Is(err, ErrDenied) {
		return nil, "denied", err
	}
	if err != nil {
		return nil, "internal", err
	}
	return struct {
		Places []RouteView `json:"places"`
	}{Places: routes}, "", nil
}

func (s *Service) handlePlacesList(ctx context.Context, source string, _ []byte) (any, string, error) {
	places, err := s.PlacesList(ctx, source)
	if errors.Is(err, ErrDenied) {
		return nil, "denied", err
	}
	if err != nil {
		return nil, "internal", err
	}
	return struct {
		Places []PlaceView `json:"places"`
	}{Places: places}, "", nil
}

func (s *Service) handleAdminSync(ctx context.Context, _ string, data []byte) (any, string, error) {
	var req struct {
		Instances []InstanceInfo `json:"instances"`
	}
	if err := json.Unmarshal(data, &req); err != nil || req.Instances == nil {
		return nil, "bad_request", errors.New("некорректный список экземпляров")
	}
	if err := s.store.SyncInstances(ctx, req.Instances, s.now().UTC()); err != nil {
		if errors.Is(err, ErrBadInput) {
			return nil, "bad_request", err
		}
		return nil, "internal", err
	}
	return map[string]bool{"ok": true}, "", nil
}

func (s *Service) handleAdminSpheres(ctx context.Context, _ string, _ []byte) (any, string, error) {
	spheres, err := s.store.Spheres(ctx)
	if err != nil {
		return nil, "internal", err
	}
	return struct {
		Spheres []Sphere `json:"spheres"`
	}{Spheres: spheres}, "", nil
}

func (s *Service) handleAdminServiceGet(ctx context.Context, _ string, data []byte) (any, string, error) {
	var req struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal(data, &req); err != nil || req.Instance == "" {
		return nil, "bad_request", errors.New("нужен instance")
	}
	spheres, err := s.store.ServiceSpheres(ctx, req.Instance)
	if err != nil {
		return nil, "internal", err
	}
	return struct {
		Spheres []string `json:"spheres"`
	}{Spheres: spheres}, "", nil
}

func (s *Service) handleAdminServiceSet(ctx context.Context, _ string, data []byte) (any, string, error) {
	var req struct {
		Instance string   `json:"instance"`
		Spheres  []string `json:"spheres"`
	}
	if err := json.Unmarshal(data, &req); err != nil || req.Instance == "" {
		return nil, "bad_request", errors.New("нужен instance")
	}
	if err := s.store.SetServiceSpheres(ctx, req.Instance, req.Spheres); err != nil {
		if errors.Is(err, ErrBadInput) {
			return nil, "bad_request", err
		}
		return nil, "internal", err
	}
	return map[string]bool{"ok": true}, "", nil
}

func (s *Service) handleAdminInstanceUsage(ctx context.Context, _ string, data []byte) (any, string, error) {
	var req struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal(data, &req); err != nil || req.Instance == "" {
		return nil, "bad_request", errors.New("нужен instance")
	}
	usage, err := s.store.InstanceUsage(ctx, req.Instance)
	if err != nil {
		return nil, "internal", err
	}
	return usage, "", nil
}

func (s *Service) handleAdminStatus(ctx context.Context, _ string, _ []byte) (any, string, error) {
	st, err := s.Status(ctx)
	return st, "internal", err
}

// SyncFromCore asks the core for the current installed instances; when the core
// is down, the gatekeeper continues operating from its cached instances table.
func (s *Service) SyncFromCore(ctx context.Context) error {
	nc := s.conn()
	if nc == nil || !nc.IsConnected() {
		return errors.New("шина недоступна")
	}
	now := s.now().UTC()
	msg := nats.NewMsg("rpc.core.v1.instances.list")
	msg.Data = []byte("{}")
	msg.Header.Set("ce-specversion", "1.0")
	msg.Header.Set("ce-id", NewULID(now))
	msg.Header.Set("ce-source", "alterme://gate")
	msg.Header.Set("ce-type", "core.instances.list.v1")
	msg.Header.Set("ce-time", now.Format(time.RFC3339Nano))
	msg.Header.Set("content-type", "application/json")
	msg.Header.Set("traceparent", NewTraceparent())

	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	reply, err := nc.RequestMsgWithContext(cctx, msg)
	if err != nil {
		return err
	}
	if reply.Header.Get("ce-type") != "core.instances.list.reply.v1" || !s.verifyCoreSyncMessage(reply, msg.Header.Get("ce-id")) {
		return errors.New("некорректная подпись списка экземпляров")
	}
	if st := reply.Header.Get("alter-status"); st != "" && st != "ok" {
		return errors.New(st)
	}
	var res struct {
		Instances []InstanceInfo `json:"instances"`
	}
	if err := json.Unmarshal(reply.Data, &res); err != nil {
		return err
	}
	if res.Instances == nil {
		return errors.New("некорректный список экземпляров")
	}
	return s.store.SyncInstances(ctx, res.Instances, s.now().UTC())
}
