package instances

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
	"github.com/poznik/alterme/core/internal/store"
)

var (
	ErrJetStreamQuota   = errors.New("недостаточно квоты JetStream")
	ErrStreamConflict   = errors.New("имя потока JetStream занято другим типом события")
	ErrQuotaUnavailable = errors.New("не удалось проверить квоту JetStream, повторите попытку")
)

// An existing stream keeps its actual cap, even if an older version created
// it or it no longer has subscribers. Never shrink it to make an install fit.
type busUsage struct {
	limit    int64
	reserved int64
	existing map[string][]string
}

func (m *Manager) readBusUsage(ctx context.Context) (busUsage, error) {
	var usage busUsage
	if m.bus == nil {
		return usage, ErrQuotaUnavailable
	}
	nc, err := m.bus.Core()
	if err != nil {
		return usage, err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		return usage, err
	}
	account, err := js.AccountInfo(ctx)
	if err != nil {
		return usage, err
	}
	// With "jetstream: enabled" NATS reports an unlimited account even
	// though the server itself has a finite max_file_store.
	usage.limit = natsconf.FileStoreBytes
	if cap := account.Limits.MaxStore; cap >= 0 {
		usage.limit = min(usage.limit, cap)
	}
	usage.existing = make(map[string][]string)
	streams := js.ListStreams(ctx)
	for info := range streams.Info() {
		if info.Config.Storage != jetstream.FileStorage {
			continue
		}
		if _, seen := usage.existing[info.Config.Name]; seen {
			continue
		}
		usage.existing[info.Config.Name] = info.Config.Subjects
		usage.reserved += max(info.Config.MaxBytes, int64(info.State.Bytes))
	}
	if err := streams.Err(); err != nil {
		return usage, err
	}
	usage.reserved = max(usage.reserved, int64(account.ReservedStore))
	return usage, nil
}

// Streams are shared by name across publishers, subscribers and versions.
type streamReservation struct {
	bytes    int64
	subjects []string
}

type busPlan map[string]streamReservation

func newBusPlan() busPlan {
	return busPlan{
		manifest.GateStream:       {natsconf.AuditBytes, manifest.GateSubjects},
		manifest.DeadLetterStream: {natsconf.DeadLetterBytes, []string{"evt.sys.dead-letter.v1.*"}},
	}
}

func (plan busPlan) include(name string, mod *manifest.Manifest) error {
	for _, event := range mod.EventTypes() {
		stream, subjects := manifest.StreamName(event), manifest.StreamSubjects(event)
		// Dots and hyphens both map to underscores in a stream name.
		if previous, ok := plan[stream]; ok && !slices.Equal(previous.subjects, subjects) {
			return fmt.Errorf("%w: %s", ErrStreamConflict, stream)
		}
		plan[stream] = streamReservation{natsconf.EventBytes(event), subjects}
	}
	if mod.Storage.Inbox {
		plan["OBJ_"+manifest.Bucket(name)] = streamReservation{bytes: natsconf.InboxBytes}
	}
	return nil
}

func (plan busPlan) check(usage busUsage) error {
	var extra int64
	for name, want := range plan {
		if subjects, exists := usage.existing[name]; !exists {
			extra += want.bytes
		} else if want.subjects != nil && !slices.Equal(want.subjects, subjects) {
			return fmt.Errorf("%w: %s", ErrStreamConflict, name)
		}
	}
	if deficit := usage.reserved + extra - usage.limit; deficit > 0 {
		const mib = 1 << 20
		return fmt.Errorf("%w: не хватает %d МиБ (лимит %d МиБ, резерв %d МиБ, дополнительно %d МиБ)",
			ErrJetStreamQuota, (deficit+mib-1)/mib, usage.limit/mib, (usage.reserved+mib-1)/mib, (extra+mib-1)/mib)
	}
	return nil
}

// Serialize admission only. A second request must see a proposed version
// even before the first operation creates a stream or commits its manifest.
func (m *Manager) reserveBus(ctx context.Context, name string, mod *manifest.Manifest) (func(), error) {
	m.quotaMu.Lock()
	defer m.quotaMu.Unlock()
	if _, busy := m.pendingBus[name]; busy {
		return nil, ErrBusy
	}
	rows, err := m.store.Instances(ctx)
	if err != nil {
		return nil, err
	}
	plan := newBusPlan()
	for _, row := range rows {
		if row.Phase == store.PhaseRemoving {
			continue
		}
		installed, err := manifest.Parse(row.Manifest)
		if err != nil {
			return nil, fmt.Errorf("манифест %s: %w", row.Name, err)
		}
		if err := plan.include(row.Name, installed); err != nil {
			return nil, err
		}
	}
	for other, pending := range m.pendingBus {
		if err := plan.include(other, pending); err != nil {
			return nil, err
		}
	}
	if err := plan.include(name, mod); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	usage, err := m.busUsage(ctx)
	// A NATS reload can briefly disable JetStream. Retry the whole snapshot once.
	if errors.Is(err, jetstream.ErrJetStreamNotEnabled) {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(50 * time.Millisecond):
			usage, err = m.busUsage(ctx)
		}
	}
	if err != nil {
		m.logger.Warn("read JetStream reservations", "err", err)
		return nil, ErrQuotaUnavailable
	}
	if err := plan.check(usage); err != nil {
		return nil, err
	}
	m.pendingBus[name] = mod
	return func() {
		m.quotaMu.Lock()
		delete(m.pendingBus, name)
		m.quotaMu.Unlock()
	}, nil
}
