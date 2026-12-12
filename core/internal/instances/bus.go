package instances

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
)

const (
	streamMaxAge      = 7 * 24 * time.Hour
	deadLetterMaxAge  = 30 * 24 * time.Hour
	dedupWindow       = 2 * time.Minute
	bucketTTL         = 24 * time.Hour
	consumerAckWait   = 30 * time.Second
	consumerMaxDeliv  = 5
	consumerMaxAckPen = 64
)

// A concurrent install can reload NATS permissions while JetStream is
// provisioning this instance. Retry the idempotent checks only during that gap.
func (m *Manager) provisionBus(ctx context.Context, name string, mod *manifest.Manifest) error {
	for delay := 50 * time.Millisecond; ; delay *= 2 {
		err := m.ensureBus(ctx, name, mod)
		if !isNATSReloadGap(err) || delay > 400*time.Millisecond {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func isNATSReloadGap(err error) bool {
	return errors.Is(err, nats.ErrNoResponders) ||
		errors.Is(err, nats.ErrJetStreamNotEnabled) ||
		errors.Is(err, nats.ErrJetStreamNotEnabledForAccount)
}

func ensureInstanceBus(ctx context.Context, nc *nats.Conn, instance string, m *manifest.Manifest) error {
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		return fmt.Errorf("jetstream: %w", err)
	}
	if err := ensureStream(js, &nats.StreamConfig{
		Name:       manifest.DeadLetterStream,
		Subjects:   []string{"evt.sys.dead-letter.v1.*"},
		Storage:    nats.FileStorage,
		Discard:    nats.DiscardOld,
		MaxAge:     deadLetterMaxAge,
		MaxBytes:   natsconf.DeadLetterBytes,
		Duplicates: dedupWindow,
	}); err != nil {
		return err
	}
	for _, t := range m.EventTypes() {
		if err := ensureStream(js, &nats.StreamConfig{
			Name:       manifest.StreamName(t),
			Subjects:   manifest.StreamSubjects(t),
			Storage:    nats.FileStorage,
			Discard:    nats.DiscardOld,
			MaxAge:     streamMaxAge,
			MaxBytes:   natsconf.EventBytes(t),
			Duplicates: dedupWindow,
		}); err != nil {
			return err
		}
	}
	if m.Storage.Inbox {
		bucket := manifest.Bucket(instance)
		_, err := js.ObjectStore(bucket)
		if errors.Is(err, nats.ErrBucketNotFound) || errors.Is(err, nats.ErrStreamNotFound) {
			_, err = js.CreateObjectStore(&nats.ObjectStoreConfig{
				Bucket:   bucket,
				Storage:  nats.FileStorage,
				TTL:      bucketTTL,
				MaxBytes: natsconf.InboxBytes,
			})
		}
		if err != nil {
			return fmt.Errorf("бакет %s: %w", bucket, err)
		}
	}

	for _, t := range m.Uses.Events {
		stream := manifest.StreamName(t)
		consumer := manifest.ConsumerName(instance, t)
		if _, err := js.ConsumerInfo(stream, consumer); errors.Is(err, nats.ErrConsumerNotFound) {
			if _, err := js.AddConsumer(stream, &nats.ConsumerConfig{
				Durable:       consumer,
				AckPolicy:     nats.AckExplicitPolicy,
				FilterSubject: "evt." + t + ".*",
				AckWait:       consumerAckWait,
				MaxDeliver:    consumerMaxDeliv,
				MaxAckPending: consumerMaxAckPen,
				DeliverPolicy: nats.DeliverAllPolicy,
			}); err != nil {
				return fmt.Errorf("потребитель %s/%s: %w", stream, consumer, err)
			}
		} else if err != nil {
			return fmt.Errorf("потребитель %s/%s: %w", stream, consumer, err)
		}
	}
	return nil
}

func ensureStream(js nats.JetStreamContext, cfg *nats.StreamConfig) error {
	if info, err := js.StreamInfo(cfg.Name); err == nil {
		if !slices.Equal(info.Config.Subjects, cfg.Subjects) {
			return fmt.Errorf("%w: %s", ErrStreamConflict, cfg.Name)
		}
		return nil
	} else if !errors.Is(err, nats.ErrStreamNotFound) {
		return fmt.Errorf("поток %s: %w", cfg.Name, err)
	}
	if _, err := js.AddStream(cfg); err != nil {
		return fmt.Errorf("поток %s: %w", cfg.Name, err)
	}
	return nil
}

func cleanupInstanceBus(ctx context.Context, nc *nats.Conn, instance string, m *manifest.Manifest) error {
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		return fmt.Errorf("jetstream: %w", err)
	}
	var firstErr error
	if m != nil {
		for _, t := range m.Uses.Events {
			stream := manifest.StreamName(t)
			consumer := manifest.ConsumerName(instance, t)
			if err := js.DeleteConsumer(stream, consumer); err != nil &&
				!errors.Is(err, nats.ErrConsumerNotFound) &&
				!errors.Is(err, nats.ErrStreamNotFound) && firstErr == nil {
				firstErr = fmt.Errorf("удаление потребителя %s/%s: %w", stream, consumer, err)
			}
		}
	}
	bucket := manifest.Bucket(instance)
	if err := js.DeleteObjectStore(bucket); err != nil &&
		!errors.Is(err, nats.ErrBucketNotFound) &&
		!errors.Is(err, nats.ErrStreamNotFound) && firstErr == nil {
		firstErr = fmt.Errorf("удаление бакета %s: %w", bucket, err)
	}
	return firstErr
}

// cleanupRemovedConsumers deletes durable consumers for events no longer in newM.Uses.Events.
func cleanupRemovedConsumers(nc *nats.Conn, instance string, oldM, newM *manifest.Manifest) error {
	if nc == nil || !nc.IsConnected() || oldM == nil || newM == nil {
		return nil
	}
	keep := make(map[string]bool, len(newM.Uses.Events))
	for _, t := range newM.Uses.Events {
		keep[t] = true
	}
	js, err := nc.JetStream()
	if err != nil {
		return fmt.Errorf("jetstream: %w", err)
	}
	var firstErr error
	for _, t := range oldM.Uses.Events {
		if keep[t] {
			continue
		}
		stream := manifest.StreamName(t)
		consumer := manifest.ConsumerName(instance, t)
		if err := js.DeleteConsumer(stream, consumer); err != nil &&
			!errors.Is(err, nats.ErrConsumerNotFound) &&
			!errors.Is(err, nats.ErrStreamNotFound) && firstErr == nil {
			firstErr = fmt.Errorf("удаление потребителя %s/%s: %w", stream, consumer, err)
		}
	}
	return firstErr
}
