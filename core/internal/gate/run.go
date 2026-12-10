package gate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

type runtimeConfig struct {
	NATSURL  string `json:"nats_url"`
	Listen   string `json:"listen"`
	CoreNKey string `json:"core_nkey"`
}

// Run starts the gatekeeper daemon: opens /data/gate.db, connects to NATS as
// gate, serves rpc.gate.v1.*, runs live canary and health loops and serves the
// HTTP API/UI until ctx is cancelled.
func Run(ctx context.Context, dataDir, runDir string, web fs.FS, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	st, err := Open(ctx, filepath.Join(dataDir, "gate.db"))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	if _, err := st.EnsureKey(ctx, time.Now().UTC()); err != nil {
		return err
	}

	cfgBytes, err := os.ReadFile(filepath.Join(runDir, "gate.json"))
	if err != nil {
		return fmt.Errorf("gate.json: %w", err)
	}
	var cfg runtimeConfig
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		return fmt.Errorf("gate.json: %w", err)
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8080"
	}

	seedBytes, err := os.ReadFile(filepath.Join(runDir, "nats.creds"))
	if err != nil {
		return fmt.Errorf("nats.creds: %w", err)
	}
	kp, err := nkeys.FromSeed([]byte(strings.TrimSpace(string(seedBytes))))
	if err != nil {
		return fmt.Errorf("nats.creds: %w", err)
	}
	pub, err := kp.PublicKey()
	if err != nil {
		return fmt.Errorf("nats.creds: %w", err)
	}

	svc := NewService(st, nil, logger, time.Now)
	svc.corePublicKey, err = publicUserKey(cfg.CoreNKey)
	if err != nil {
		return fmt.Errorf("gate.json: core_nkey: %w", err)
	}

	nc, err := nats.Connect(
		cfg.NATSURL,
		nats.Name("alterme-gate"),
		nats.CustomInboxPrefix("_INBOX.gate"),
		nats.Nkey(pub, kp.Sign),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2*time.Second),
		nats.Timeout(5*time.Second),
	)
	if err != nil {
		return fmt.Errorf("nats connect: %w", err)
	}
	defer nc.Close()

	// Wait briefly for the first NATS connection, or proceed so reconnects catch up.
	waitDeadline := time.Now().Add(15 * time.Second)
	for !nc.IsConnected() && time.Now().Before(waitDeadline) && ctx.Err() == nil {
		time.Sleep(200 * time.Millisecond)
	}

	subs, err := svc.ServeBus(ctx, nc)
	if err != nil {
		return fmt.Errorf("serve bus: %w", err)
	}
	defer func() {
		for _, sub := range subs {
			_ = sub.Unsubscribe()
		}
	}()

	// Sync instances from the core once reachable without blocking startup if core is down.
	go syncInitialInstances(ctx, svc, logger)
	go svc.RunHealthLoop(ctx)
	go svc.RunCanaryLoop(ctx)
	go prunePassLogLoop(ctx, st, logger)

	keyPath := filepath.Join(runDir, "proxy.key")
	keyFn := func() ([]byte, error) {
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, err
		}
		return base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           NewHTTPHandler(svc, keyFn, web),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	errc := make(chan error, 1)
	go func() {
		logger.Info("gate listening", "addr", cfg.Listen)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutCtx)
}

func syncInitialInstances(ctx context.Context, svc *Service, logger *slog.Logger) {
	for i := 0; i < 6 && ctx.Err() == nil; i++ {
		if err := svc.SyncFromCore(ctx); err == nil {
			return
		} else {
			logger.Debug("initial core instances sync deferred", "err", err)
		}
		t := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func prunePassLogLoop(ctx context.Context, st *Store, logger *slog.Logger) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := st.PrunePassLog(ctx, time.Now().UTC().Add(-PassLogRetention)); err != nil {
				logger.Warn("prune pass log", "err", err)
			} else if n > 0 {
				logger.Info("pruned pass log", "count", n)
			}
		}
	}
}
