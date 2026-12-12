package system

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/nats-io/nats.go"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
)

const (
	gateProxySecret = "gate.proxy_key"
	gateHTTPPort    = "8080"
)

// CanarySummary describes the latest live canary run reported by the gatekeeper.
type CanarySummary struct {
	Status  string `json:"status"` // idle | ok | leak | silent
	At      string `json:"at,omitempty"`
	Message string `json:"message,omitempty"`
}

// GateDetails is returned in Status.Details for the gatekeeper component card.
type GateDetails struct {
	KID       string        `json:"kid,omitempty"`
	Issued24h int           `json:"issued_24h"`
	Denied24h int           `json:"denied_24h"`
	Canary    CanarySummary `json:"canary"`
}

// Gate is the gatekeeper system component (<install>-gate).
type Gate struct {
	sup     *Supervisor
	bus     *NATS
	st      Store
	confDir string // /run/alterme/instances/gate
	version string

	mu         sync.Mutex
	sub        *nats.Subscription
	streamOK   bool
	details    *GateDetails
	lastCanary string
}

// NewGate returns the gatekeeper component. confDir is shared through the
// <install>-instances volume with Subpath "gate".
func NewGate(sup *Supervisor, bus *NATS, st Store, confDir, version string) *Gate {
	return &Gate{sup: sup, bus: bus, st: st, confDir: confDir, version: version}
}

func (g *Gate) Name() string { return "gate" }

func (g *Gate) Image() Image {
	return Image{
		Name:   "alterme-core",
		Tag:    g.version,
		Digest: g.sup.CoreImage(),
		Local:  true,
	}
}

func (g *Gate) Volumes() []string { return []string{g.sup.ContainerName("gate")} }

// UpstreamURL is the HTTP address of the gatekeeper UI inside the installation network.
func (g *Gate) UpstreamURL() *url.URL {
	return &url.URL{Scheme: "http", Host: g.sup.ContainerName("gate") + ":" + gateHTTPPort}
}

// Details returns the cached gatekeeper metrics for the Health page.
func (g *Gate) Details() any {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.details == nil {
		return nil
	}
	cp := *g.details
	return &cp
}

func (g *Gate) Spec() container.CreateRequest {
	pids := int64(128)
	return container.CreateRequest{
		Config: &container.Config{
			User: nonroot,
			Cmd:  []string{"gate", "--data", "/data", "--run", "/run/alterme"},
			Env:  []string{"ALTERME_RUN=/run/alterme"},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    container.NetworkMode(g.sup.cfg.Install),
			RestartPolicy:  container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			LogConfig:      logConfig,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges"},
			ReadonlyRootfs: true,
			Tmpfs:          map[string]string{"/tmp": "size=32m,mode=1777"},
			Resources: container.Resources{
				Memory:    128 << 20,
				PidsLimit: &pids,
			},
			Mounts: []mount.Mount{
				{Type: mount.TypeVolume, Source: g.sup.ContainerName("gate"), Target: "/data"},
				{
					Type:          mount.TypeVolume,
					Source:        g.sup.ContainerName("instances"),
					Target:        "/run/alterme",
					ReadOnly:      true,
					VolumeOptions: &mount.VolumeOptions{Subpath: "gate"},
				},
			},
		},
	}
}

// ProxyKey returns the shared HMAC secret used by uiproxy to sign requests to gate.
func (g *Gate) ProxyKey(ctx context.Context) ([]byte, error) {
	raw, err := g.st.ComponentSecret(ctx, gateProxySecret, g.sup.cfg.Now(), func() ([]byte, error) {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		return []byte(base64.RawURLEncoding.EncodeToString(b)), nil
	})
	if err != nil {
		return nil, err
	}
	return base64.RawURLEncoding.DecodeString(string(raw))
}

func (g *Gate) proxyKeyEncoded(ctx context.Context) ([]byte, error) {
	return g.st.ComponentSecret(ctx, gateProxySecret, g.sup.cfg.Now(), func() ([]byte, error) {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		return []byte(base64.RawURLEncoding.EncodeToString(b)), nil
	})
}

func (g *Gate) Prepare(ctx context.Context, _ bool) error {
	users, err := natsconf.EnsureUsers(ctx, g.st, g.sup.cfg.Now())
	if err != nil {
		return err
	}
	u, ok := natsconf.User(users, natsconf.UserGate)
	if !ok {
		return errors.New("учётка шины для вахтёра не создана")
	}
	core, ok := natsconf.User(users, natsconf.UserCore)
	if !ok {
		return errors.New("учётка шины для ядра не создана")
	}
	proxyKey, err := g.proxyKeyEncoded(ctx)
	if err != nil {
		return err
	}
	if g.confDir != "" {
		if err := os.MkdirAll(g.confDir, 0o755); err != nil {
			return fmt.Errorf("каталог %s: %w", g.confDir, err)
		}
		_ = os.Chmod(g.confDir, 0o755)
		cfgBody, err := json.Marshal(struct {
			NATSURL  string `json:"nats_url"`
			Listen   string `json:"listen"`
			CoreNKey string `json:"core_nkey"`
		}{
			NATSURL:  g.bus.URL(),
			Listen:   ":" + gateHTTPPort,
			CoreNKey: core.PublicKey,
		})
		if err != nil {
			return err
		}
		if err := writeFileIfChanged(filepath.Join(g.confDir, "gate.json"), cfgBody); err != nil {
			return err
		}
		if err := writeFileIfChanged(filepath.Join(g.confDir, "nats.creds"), u.Seed); err != nil {
			return err
		}
		if err := writeFileIfChanged(filepath.Join(g.confDir, "proxy.key"), proxyKey); err != nil {
			return err
		}
	}
	g.ensureAuditStream(ctx)
	return nil
}

func (g *Gate) ensureAuditStream(ctx context.Context) {
	g.mu.Lock()
	done := g.streamOK
	g.mu.Unlock()
	if done || g.bus == nil {
		return
	}
	nc, err := g.bus.Core()
	if err != nil || !nc.IsConnected() {
		return
	}
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		return
	}
	if _, err := js.StreamInfo(manifest.GateStream); err == nil {
		g.mu.Lock()
		g.streamOK = true
		g.mu.Unlock()
		return
	} else if !errors.Is(err, nats.ErrStreamNotFound) {
		return
	}
	if _, err := js.AddStream(&nats.StreamConfig{
		Name:       manifest.GateStream,
		Subjects:   manifest.GateSubjects,
		Storage:    nats.FileStorage,
		Discard:    nats.DiscardOld,
		MaxAge:     7 * 24 * time.Hour,
		MaxBytes:   natsconf.AuditBytes,
		Duplicates: 2 * time.Minute,
	}); err == nil {
		g.mu.Lock()
		g.streamOK = true
		g.mu.Unlock()
	}
}

func (g *Gate) BeforeCreate(ctx context.Context) error {
	return g.sup.Chown(ctx, g.sup.ContainerName("gate"), nonroot)
}

func (g *Gate) Check(ctx context.Context) error {
	nc, err := g.bus.Core()
	if err != nil {
		return err
	}
	if !nc.IsConnected() {
		return errors.New("шина недоступна")
	}
	g.ensureAuditStream(ctx)
	g.ensureHealthSub(nc)

	keysRaw, err := busRequest(ctx, nc, "rpc.gate.v1.keys", "gate.keys.v1", []byte("{}"))
	if err != nil {
		return fmt.Errorf("jwks: %w", err)
	}
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Crv string `json:"crv"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(keysRaw, &jwks); err != nil || len(jwks.Keys) == 0 {
		return errors.New("у вахтёра нет ключей подписи")
	}

	statusRaw, err := busRequest(ctx, nc, "rpc.gate.v1.admin.status", "gate.admin.status.v1", []byte("{}"))
	if err != nil {
		return err
	}
	var det GateDetails
	if err := json.Unmarshal(statusRaw, &det); err != nil {
		return fmt.Errorf("статус вахтёра: %w", err)
	}
	g.mu.Lock()
	g.details = &det
	g.mu.Unlock()
	g.recordCanary(ctx, det.Canary.Status, det.Canary.Message)
	if det.Canary.Status == "leak" {
		if det.Canary.Message != "" {
			return errors.New(det.Canary.Message)
		}
		return errors.New("канарейка обнаружила утечку данных")
	}
	return nil
}

func (g *Gate) ensureHealthSub(nc *nats.Conn) {
	g.mu.Lock()
	sub := g.sub
	g.mu.Unlock()
	if sub != nil && sub.IsValid() {
		return
	}
	newSub, err := nc.Subscribe("sys.gate.health", g.handleHealth)
	if err != nil {
		return
	}
	g.mu.Lock()
	if g.sub != nil && g.sub.IsValid() {
		_ = newSub.Unsubscribe()
	} else {
		g.sub = newSub
	}
	g.mu.Unlock()
}

func (g *Gate) handleHealth(msg *nats.Msg) {
	var body struct {
		Status string `json:"status"`
		Checks []struct {
			Name    string `json:"name"`
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"checks"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(msg.Data, &body); err != nil {
		return
	}
	for _, c := range body.Checks {
		if c.Name != "canary" {
			continue
		}
		status := "ok"
		switch {
		case c.Status == "failing":
			status = "leak"
		case c.Status == "degraded":
			status = "silent"
		case c.Message == "нечего проверять":
			status = "idle"
		}
		g.recordCanary(context.Background(), status, c.Message)
	}
}

func (g *Gate) recordCanary(ctx context.Context, status, msg string) {
	if status == "" || status == "idle" {
		return
	}
	g.mu.Lock()
	prev := g.lastCanary
	g.lastCanary = status
	g.mu.Unlock()
	if prev == status {
		return
	}
	var kind string
	switch status {
	case "ok":
		if prev == "" {
			return
		}
		kind = KindCanaryOK
	case "leak":
		kind = KindCanaryLeak
	case "silent":
		kind = KindCanarySilent
	default:
		return
	}
	g.sup.Record(ctx, g.Name(), kind, msg, nil)
}

func busRequest(ctx context.Context, nc *nats.Conn, subject, msgType string, body []byte) ([]byte, error) {
	msg := nats.NewMsg(subject)
	msg.Data = body
	msg.Header.Set("ce-specversion", "1.0")
	msg.Header.Set("ce-id", newULID(time.Now().UTC()))
	msg.Header.Set("ce-source", "alterme://core")
	msg.Header.Set("ce-type", msgType)
	msg.Header.Set("ce-time", time.Now().UTC().Format(time.RFC3339Nano))
	msg.Header.Set("content-type", "application/json")
	msg.Header.Set("traceparent", newTraceparent())

	reply, err := nc.RequestMsgWithContext(ctx, msg)
	if err != nil {
		return nil, err
	}
	status := reply.Header.Get("alter-status")
	if status != "" && status != "ok" {
		var errBody struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(reply.Data, &errBody)
		if errBody.Message != "" {
			return nil, fmt.Errorf("%s: %s", status, errBody.Message)
		}
		return nil, errors.New(status)
	}
	return reply.Data, nil
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func newULID(t time.Time) string {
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

func newTraceparent() string {
	var tid [16]byte
	var sid [8]byte
	_, _ = rand.Read(tid[:])
	_, _ = rand.Read(sid[:])
	return "00-" + hex.EncodeToString(tid[:]) + "-" + hex.EncodeToString(sid[:]) + "-01"
}

func writeFileIfChanged(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("файл %s: %w", path, err)
	}
	name := tmp.Name()
	cleanup := func() { _ = os.Remove(name) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	if err := tmp.Chmod(0o444); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o644)
	if err := os.Rename(name, path); err != nil {
		cleanup()
		return fmt.Errorf("файл %s: %w", path, err)
	}
	return nil
}
