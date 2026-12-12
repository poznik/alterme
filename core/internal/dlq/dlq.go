// Package dlq handles dead-letter messages in JetStream: capturing
// MAX_DELIVERIES advisories into DEAD_LETTER, listing metadata without body
// contents, replaying and discarding messages.
package dlq

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
)

const (
	deadLetterMaxAge = 30 * 24 * time.Hour
	dedupWindow      = 2 * time.Minute
	defaultLimit     = 50
	maxLimit         = 200
)

// ErrNotFound means the requested dead letter sequence does not exist.
var ErrNotFound = errors.New("мёртвое письмо не найдено")

// Bus provides the core NATS connection.
type Bus interface {
	Core() (*nats.Conn, error)
}

// Config configures a DLQ Manager.
type Config struct {
	Bus    Bus
	Logger *slog.Logger
	Now    func() time.Time
}

// Item describes one dead-letter entry. It intentionally omits message Data so
// the core never exposes user payloads in the UI.
type Item struct {
	Seq        uint64    `json:"seq"`
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	Source     string    `json:"source"`
	Instance   string    `json:"instance"`
	Time       string    `json:"time"`
	StoredAt   time.Time `json:"stored_at"`
	Spheres    []string  `json:"spheres,omitempty"`
	Subject    string    `json:"subject"`
	Stream     string    `json:"stream"`
	StreamSeq  uint64    `json:"stream_seq"`
	Consumer   string    `json:"consumer"`
	Deliveries int       `json:"deliveries"`
	Reason     string    `json:"reason"`
	Error      string    `json:"error"`
}

// Filter scopes List queries.
type Filter struct {
	Instance  string
	Reason    string
	Limit     int
	BeforeSeq uint64
}

// Manager monitors JetStream MAX_DELIVERIES advisories and operates on DEAD_LETTER.
type Manager struct {
	bus    Bus
	logger *slog.Logger
	now    func() time.Time
}

// NewManager creates a dead-letter Manager.
func NewManager(cfg Config) *Manager {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Manager{bus: cfg.Bus, logger: cfg.Logger, now: cfg.Now}
}

// Run ensures DEAD_LETTER exists and subscribes to JetStream MAX_DELIVERIES
// advisories until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	if m.bus == nil {
		return
	}
	var sub *nats.Subscription
	streamReady := false
	defer func() {
		if sub != nil {
			_ = sub.Unsubscribe()
		}
	}()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		nc, err := m.bus.Core()
		if err == nil && nc.IsConnected() {
			if !streamReady {
				if serr := m.EnsureStream(ctx, nc); serr == nil {
					streamReady = true
				}
			}
			if sub == nil || !sub.IsValid() {
				if s, serr := nc.Subscribe("$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES.>", m.handleAdvisoryMsg); serr == nil {
					sub = s
				}
			}
		} else {
			streamReady = false
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// EnsureStream creates the DEAD_LETTER stream if it does not exist yet.
func (m *Manager) EnsureStream(ctx context.Context, nc *nats.Conn) error {
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		return err
	}
	if _, err := js.StreamInfo(manifest.DeadLetterStream); err == nil {
		return nil
	} else if !errors.Is(err, nats.ErrStreamNotFound) {
		return err
	}
	_, err = js.AddStream(&nats.StreamConfig{
		Name:       manifest.DeadLetterStream,
		Subjects:   []string{"evt.sys.dead-letter.v1.*"},
		Storage:    nats.FileStorage,
		Discard:    nats.DiscardOld,
		MaxAge:     deadLetterMaxAge,
		MaxBytes:   natsconf.DeadLetterBytes,
		Duplicates: dedupWindow,
	})
	return err
}

type maxDeliveriesAdvisory struct {
	Stream     string `json:"stream"`
	Consumer   string `json:"consumer"`
	StreamSeq  uint64 `json:"stream_seq"`
	Deliveries int    `json:"deliveries"`
}

func (m *Manager) handleAdvisoryMsg(msg *nats.Msg) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.ProcessAdvisory(ctx, msg.Data); err != nil {
		m.logger.Warn("dead letter advisory failed", "err", err)
	}
}

// ProcessAdvisory handles one JetStream MAX_DELIVERIES advisory payload.
func (m *Manager) ProcessAdvisory(ctx context.Context, payload []byte) error {
	var adv maxDeliveriesAdvisory
	if err := json.Unmarshal(payload, &adv); err != nil {
		return fmt.Errorf("dlq: decode advisory: %w", err)
	}
	if adv.Stream == "" || adv.Stream == manifest.DeadLetterStream || strings.HasPrefix(adv.Stream, "OBJ_") {
		return nil
	}
	instance, _, ok := strings.Cut(adv.Consumer, "--")
	if !ok || instance == "" {
		return nil
	}
	nc, err := m.bus.Core()
	if err != nil {
		return err
	}
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		return err
	}
	if err := m.EnsureStream(ctx, nc); err != nil {
		return err
	}
	orig, err := js.GetMsg(adv.Stream, adv.StreamSeq)
	if err != nil {
		if errors.Is(err, nats.ErrMsgNotFound) {
			return nil
		}
		return fmt.Errorf("dlq: get %s#%d: %w", adv.Stream, adv.StreamSeq, err)
	}

	dl := buildDeadLetterMsg(orig.Subject, orig.Data, orig.Header, instance, adv)
	if _, err := js.PublishMsg(dl); err != nil {
		return fmt.Errorf("dlq: publish dead letter: %w", err)
	}
	return nil
}

func buildDeadLetterMsg(subject string, data []byte, origHdr nats.Header, instance string, adv maxDeliveriesAdvisory) *nats.Msg {
	hdr := cloneHeaders(origHdr)
	ceID := headerValue(hdr, "ce-id")
	if ceID == "" {
		ceID = "unknown"
	}
	hdr.Set("Nats-Msg-Id", fmt.Sprintf("dl-%s-%s", ceID, adv.Consumer))
	hdr.Set("alter-dl-subject", subject)
	hdr.Set("alter-dl-stream", adv.Stream)
	hdr.Set("alter-dl-seq", strconv.FormatUint(adv.StreamSeq, 10))
	hdr.Set("alter-dl-consumer", adv.Consumer)
	hdr.Set("alter-dl-deliveries", strconv.Itoa(adv.Deliveries))
	hdr.Set("alter-dl-reason", "max_deliveries")
	hdr.Set("alter-dl-error", "MaxDeliveries")

	return &nats.Msg{
		Subject: manifest.EventSubject("sys.dead-letter.v1", instance),
		Data:    data,
		Header:  hdr,
	}
}

// List returns metadata of dead letters from DEAD_LETTER, newest first.
func (m *Manager) List(ctx context.Context, f Filter) ([]Item, error) {
	if m.bus == nil {
		return []Item{}, nil
	}
	nc, err := m.bus.Core()
	if err != nil || !nc.IsConnected() {
		return nil, errors.New("шина недоступна")
	}
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		return nil, err
	}
	info, err := js.StreamInfo(manifest.DeadLetterStream)
	if errors.Is(err, nats.ErrStreamNotFound) {
		return []Item{}, nil
	}
	if err != nil {
		return nil, err
	}
	if info.State.Msgs == 0 || info.State.LastSeq == 0 {
		return []Item{}, nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}

	start := info.State.LastSeq
	if f.BeforeSeq > 0 {
		if f.BeforeSeq <= 1 {
			return []Item{}, nil
		}
		if f.BeforeSeq-1 < start {
			start = f.BeforeSeq - 1
		}
	}
	first := info.State.FirstSeq
	if first == 0 {
		first = 1
	}

	items := []Item{}
	for seq := start; seq >= first && len(items) < limit; {
		msg, err := js.GetMsg(manifest.DeadLetterStream, seq)
		if err == nil {
			item := itemFromRawMsg(msg)
			if matchesFilter(item, f) {
				items = append(items, item)
			}
		} else if !errors.Is(err, nats.ErrMsgNotFound) {
			return nil, err
		}
		if seq == first || seq == 0 {
			break
		}
		seq--
	}
	return items, nil
}

func matchesFilter(item Item, f Filter) bool {
	if f.Instance != "" && item.Instance != f.Instance {
		return false
	}
	if f.Reason != "" && item.Reason != f.Reason {
		return false
	}
	return true
}

func itemFromRawMsg(msg *nats.RawStreamMsg) Item {
	instance := ""
	if idx := strings.LastIndex(msg.Subject, "."); idx >= 0 && idx+1 < len(msg.Subject) {
		instance = msg.Subject[idx+1:]
	}
	var spheres []string
	if sp := headerValue(msg.Header, "ce-alterspheres"); sp != "" {
		for _, p := range strings.Split(sp, ",") {
			if p = strings.TrimSpace(p); p != "" {
				spheres = append(spheres, p)
			}
		}
	}
	streamSeq, _ := strconv.ParseUint(headerValue(msg.Header, "alter-dl-seq"), 10, 64)
	deliveries, _ := strconv.Atoi(headerValue(msg.Header, "alter-dl-deliveries"))
	return Item{
		Seq:        msg.Sequence,
		ID:         headerValue(msg.Header, "ce-id"),
		Type:       headerValue(msg.Header, "ce-type"),
		Source:     headerValue(msg.Header, "ce-source"),
		Instance:   instance,
		Time:       headerValue(msg.Header, "ce-time"),
		StoredAt:   msg.Time.UTC(),
		Spheres:    spheres,
		Subject:    headerValue(msg.Header, "alter-dl-subject"),
		Stream:     headerValue(msg.Header, "alter-dl-stream"),
		StreamSeq:  streamSeq,
		Consumer:   headerValue(msg.Header, "alter-dl-consumer"),
		Deliveries: deliveries,
		Reason:     headerValue(msg.Header, "alter-dl-reason"),
		Error:      headerValue(msg.Header, "alter-dl-error"),
	}
}

// Retry republishes a dead letter to its original subject (preserving ce-id
// and ce-source while stripping alter-dl-* and Nats-* headers and using a fresh
// Nats-Msg-Id) and removes it from DEAD_LETTER.
func (m *Manager) Retry(ctx context.Context, seq uint64) error {
	nc, err := m.bus.Core()
	if err != nil || !nc.IsConnected() {
		return errors.New("шина недоступна")
	}
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		return err
	}
	msg, err := js.GetMsg(manifest.DeadLetterStream, seq)
	if errors.Is(err, nats.ErrMsgNotFound) || errors.Is(err, nats.ErrStreamNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	repub, err := buildRetryMsg(msg.Subject, msg.Data, msg.Header, m.now().UTC())
	if err != nil {
		return err
	}
	if _, err := js.PublishMsg(repub); err != nil {
		return fmt.Errorf("dlq: republish %d: %w", seq, err)
	}
	if err := js.DeleteMsg(manifest.DeadLetterStream, seq); err != nil && !errors.Is(err, nats.ErrMsgNotFound) {
		return fmt.Errorf("dlq: delete %d after retry: %w", seq, err)
	}
	return nil
}

func buildRetryMsg(_ string, data []byte, origHdr nats.Header, now time.Time) (*nats.Msg, error) {
	target := headerValue(origHdr, "alter-dl-subject")
	if target == "" {
		return nil, errors.New("в мёртвом письме не указан исходный адрес")
	}
	hdr := nats.Header{}
	for k, vals := range origHdr {
		lower := strings.ToLower(k)
		if strings.HasPrefix(lower, "alter-dl-") || strings.HasPrefix(lower, "nats-") {
			continue
		}
		for _, v := range vals {
			hdr.Add(k, v)
		}
	}
	hdr.Set("Nats-Msg-Id", newULID(now))
	return &nats.Msg{
		Subject: target,
		Data:    data,
		Header:  hdr,
	}, nil
}

// Discard deletes a dead letter from DEAD_LETTER.
func (m *Manager) Discard(ctx context.Context, seq uint64) error {
	nc, err := m.bus.Core()
	if err != nil || !nc.IsConnected() {
		return errors.New("шина недоступна")
	}
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		return err
	}
	err = js.DeleteMsg(manifest.DeadLetterStream, seq)
	if errors.Is(err, nats.ErrMsgNotFound) || errors.Is(err, nats.ErrStreamNotFound) {
		return ErrNotFound
	}
	return err
}

func cloneHeaders(h nats.Header) nats.Header {
	out := nats.Header{}
	for k, vals := range h {
		for _, v := range vals {
			out.Add(k, v)
		}
	}
	return out
}

func headerValue(h nats.Header, key string) string {
	for k, vals := range h {
		if strings.EqualFold(k, key) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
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
