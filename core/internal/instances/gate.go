package instances

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

const gateTimeout = 5 * time.Second

// PlaceUsage describes a gatekeeper place referencing an instance, shown on
// the instance detail page and delete confirmation.
type PlaceUsage struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Role  string `json:"role"` // "channel" | "assistant"
}

// ErrGateUnavailable is returned when the gatekeeper cannot be reached for a
// required operation such as setting service spheres.
var ErrGateUnavailable = errors.New("вахтёр недоступен")

func (m *Manager) ensureGateCoreSub(sub *nats.Subscription) *nats.Subscription {
	if m.bus == nil {
		return nil
	}
	if sub != nil && sub.IsValid() {
		return sub
	}
	nc, err := m.bus.Core()
	if err != nil || !nc.IsConnected() {
		return nil
	}
	newSub, err := nc.Subscribe("rpc.core.v1.instances.list", m.handleCoreInstancesList)
	if err != nil {
		m.logger.Debug("subscribe rpc.core.v1.instances.list failed", "err", err)
		return nil
	}
	return newSub
}

func (m *Manager) handleCoreInstancesList(msg *nats.Msg) {
	if msg.Reply == "" {
		return
	}
	if msg.Header.Get("ce-source") != "alterme://gate" || !strings.HasPrefix(msg.Reply, "_INBOX.gate.") {
		return
	}
	ctx := context.Background()
	list, err := m.snapshotInstances(ctx)
	if err != nil {
		m.replyBus(ctx, msg, "internal", map[string]string{"code": "internal", "message": err.Error()})
		return
	}
	m.replyBus(ctx, msg, "ok", map[string]any{"instances": list})
}

func (m *Manager) replyBus(ctx context.Context, msg *nats.Msg, status string, body any) {
	nc, err := m.bus.Core()
	if err != nil {
		return
	}
	b, _ := json.Marshal(body)
	now := m.now().UTC()
	out := nats.NewMsg(msg.Reply)
	out.Data = b
	out.Header.Set("alter-status", status)
	out.Header.Set("ce-specversion", "1.0")
	out.Header.Set("ce-id", newBusULID(now))
	out.Header.Set("ce-source", "alterme://core")
	out.Header.Set("ce-type", "core.instances.list.reply.v1")
	out.Header.Set("ce-time", now.Format(time.RFC3339Nano))
	out.Header.Set("content-type", "application/json")
	if tp := msg.Header.Get("traceparent"); tp != "" {
		out.Header.Set("traceparent", tp)
	} else {
		out.Header.Set("traceparent", newBusTraceparent())
	}
	if err := m.signCoreSync(ctx, out, msg.Header.Get("ce-id")); err != nil {
		m.logger.Warn("sign instance snapshot reply", "err", err)
		return
	}
	_ = nc.PublishMsg(out)
}

func (m *Manager) signCoreSync(ctx context.Context, msg *nats.Msg, requestID string) error {
	users, err := m.store.NATSUsers(ctx)
	if err != nil {
		return err
	}
	core, ok := natsconf.User(users, natsconf.UserCore)
	if !ok || core.Account != natsconf.AccountApp {
		return errors.New("учётка ядра на шине не найдена")
	}
	key, err := nkeys.FromSeed(core.Seed)
	if err != nil {
		return err
	}
	defer key.Wipe()
	return gate.SignCoreSyncMessage(msg, requestID, key.Sign)
}

func (m *Manager) snapshotInstances(ctx context.Context) ([]gate.InstanceInfo, error) {
	rows, err := m.store.Instances(ctx)
	if err != nil {
		return nil, err
	}
	users, err := m.store.NATSUsers(ctx)
	if err != nil {
		return nil, err
	}
	publicKeys := make(map[string]string, len(users))
	for _, u := range users {
		if u.Account == natsconf.AccountApp {
			publicKeys[u.Name] = u.PublicKey
		}
	}
	out := make([]gate.InstanceInfo, 0, len(rows))
	for _, r := range rows {
		if r.Phase != store.PhaseReady {
			continue
		}
		man, err := manifest.Parse(r.Manifest)
		if err != nil {
			continue
		}
		var acts []string
		for _, t := range man.Provides.Tools {
			if t.Act != "" {
				acts = append(acts, t.Act)
			}
		}
		isChannel := false
		for _, rpc := range man.Provides.RPC {
			if rpc.Interface == "channel.v1" {
				isChannel = true
				break
			}
		}
		running := false
		if r.Desired == store.DesiredRunning {
			st, ok := m.sup.Status(componentName(r.Name))
			if !ok || st.State == system.StateUnknown {
				// Core just started and supervisor has not reconciled this container yet:
				// keep desired-running assumption instead of falsely clearing gate's cache.
				running = true
			} else {
				running = st.State == system.StateRunning || st.State == system.StateStarting
			}
		}
		access := man.Data.Access
		if access == "" {
			access = "none"
		}
		out = append(out, gate.InstanceInfo{
			Name:       r.Name,
			DataAccess: access,
			DataOwner:  man.Data.Owner,
			IsChannel:  isChannel,
			Acts:       acts,
			Running:    running,
			NKey:       publicKeys[natsconf.ModuleUser(r.Name)],
		})
	}
	return out, nil
}

func (m *Manager) markGateDirty() {
	m.pulseMu.Lock()
	m.gateDirty = true
	m.pulseMu.Unlock()
}

func (m *Manager) flushGateSync(ctx context.Context) {
	if m.bus == nil {
		return
	}
	list, err := m.snapshotInstances(ctx)
	if err != nil {
		return
	}
	req, _ := json.Marshal(struct {
		Instances []gate.InstanceInfo `json:"instances"`
	}{Instances: list})

	m.pulseMu.Lock()
	dirty := m.gateDirty
	last := m.gateLastSync
	m.pulseMu.Unlock()
	if !dirty && string(req) == last {
		return
	}
	if _, err := m.callGateAdmin(ctx, "sync-instances", req); err == nil {
		m.pulseMu.Lock()
		m.gateDirty = false
		m.gateLastSync = string(req)
		m.pulseMu.Unlock()
	}
}

func (m *Manager) syncGate(ctx context.Context) error {
	if m.bus == nil {
		return nil
	}
	list, err := m.snapshotInstances(ctx)
	if err != nil {
		return err
	}
	req, _ := json.Marshal(struct {
		Instances []gate.InstanceInfo `json:"instances"`
	}{Instances: list})
	if _, err := m.callGateAdmin(ctx, "sync-instances", req); err != nil {
		return err
	}
	m.pulseMu.Lock()
	m.gateDirty = false
	m.gateLastSync = string(req)
	m.pulseMu.Unlock()
	return nil
}

// GateSpheres lists the spheres configured in the gatekeeper for the install screen.
func (m *Manager) GateSpheres(ctx context.Context) ([]gate.Sphere, error) {
	raw, err := m.callGateAdmin(ctx, "spheres", []byte("{}"))
	if err != nil {
		return nil, err
	}
	var res struct {
		Spheres []gate.Sphere `json:"spheres"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return res.Spheres, nil
}

func (m *Manager) getGateServiceSpheres(ctx context.Context, name string) ([]string, error) {
	body, _ := json.Marshal(map[string]string{"instance": name})
	raw, err := m.callGateAdmin(ctx, "service-get", body)
	if err != nil {
		return nil, err
	}
	var res struct {
		Spheres []string `json:"spheres"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return res.Spheres, nil
}

func (m *Manager) setGateServiceSpheres(ctx context.Context, name string, spheres []string) error {
	if spheres == nil {
		spheres = []string{}
	}
	body, _ := json.Marshal(struct {
		Instance string   `json:"instance"`
		Spheres  []string `json:"spheres"`
	}{Instance: name, Spheres: spheres})
	_, err := m.callGateAdmin(ctx, "service-set", body)
	return err
}

func (m *Manager) getGateInstanceUsage(ctx context.Context, name string) ([]PlaceUsage, error) {
	body, _ := json.Marshal(map[string]string{"instance": name})
	raw, err := m.callGateAdmin(ctx, "instance-usage", body)
	if err != nil {
		return nil, err
	}
	var res gate.InstanceUsage
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	var out []PlaceUsage
	for _, p := range res.ChannelPlaces {
		out = append(out, PlaceUsage{ID: p.ID, Title: p.Title, Role: "channel"})
	}
	for _, p := range res.AssistantPlaces {
		out = append(out, PlaceUsage{ID: p.ID, Title: p.Title, Role: "assistant"})
	}
	return out, nil
}

// UpdateServiceSpheres updates the spheres allowed for a data.access=service instance.
func (m *Manager) UpdateServiceSpheres(ctx context.Context, name string, spheres []string) error {
	lock := m.lockFor(name)
	lock.Lock()
	defer lock.Unlock()

	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return ErrInstanceNotFound
	}
	if err != nil {
		return err
	}
	if r.Phase != store.PhaseReady {
		return ErrInstalling
	}
	if r.Op != "" {
		return ErrBusy
	}
	man, err := manifest.Parse(r.Manifest)
	if err != nil {
		return err
	}
	if man.Data.Access != "service" {
		return fmt.Errorf("%w: у экземпляра нет служебного доступа", ErrInvalidServiceSpheres)
	}
	_ = m.syncGate(ctx)
	return m.setGateServiceSpheres(ctx, name, spheres)
}

func (m *Manager) callGateAdmin(ctx context.Context, method string, body []byte) ([]byte, error) {
	if m.bus == nil {
		return nil, ErrGateUnavailable
	}
	nc, err := m.bus.Core()
	if err != nil || !nc.IsConnected() {
		return nil, ErrGateUnavailable
	}
	now := m.now().UTC()
	msg := nats.NewMsg("rpc.gate.v1.admin." + method)
	msg.Data = body
	msg.Header.Set("ce-specversion", "1.0")
	msg.Header.Set("ce-id", newBusULID(now))
	msg.Header.Set("ce-source", "alterme://core")
	msg.Header.Set("ce-type", "gate.admin."+method+".v1")
	msg.Header.Set("ce-time", now.Format(time.RFC3339Nano))
	msg.Header.Set("content-type", "application/json")
	msg.Header.Set("traceparent", newBusTraceparent())
	if method == "sync-instances" || method == "service-set" {
		if err := m.signCoreSync(ctx, msg, ""); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrGateUnavailable, err)
		}
	}

	cctx, cancel := context.WithTimeout(ctx, gateTimeout)
	defer cancel()
	reply, err := nc.RequestMsgWithContext(cctx, msg)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGateUnavailable, err)
	}
	status := reply.Header.Get("alter-status")
	if status != "" && status != "ok" {
		var errBody struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(reply.Data, &errBody)
		if status == "bad_request" {
			return nil, fmt.Errorf("%w: %s", ErrInvalidServiceSpheres, errBody.Message)
		}
		if errBody.Message != "" {
			return nil, errors.New(errBody.Message)
		}
		return nil, errors.New(status)
	}
	return reply.Data, nil
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func newBusULID(t time.Time) string {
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

func newBusTraceparent() string {
	var tid [16]byte
	var sid [8]byte
	_, _ = rand.Read(tid[:])
	_, _ = rand.Read(sid[:])
	return "00-" + hex.EncodeToString(tid[:]) + "-" + hex.EncodeToString(sid[:]) + "-01"
}
