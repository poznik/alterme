// Command alterme-core runs the AlterMe control plane.
//
//	alterme-core [serve] [--listen :8443] [--data /data] [--hostnames a,b]
//	alterme-core setup-code [--data /data]
//	alterme-core version
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/server"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/tlscert"
	"github.com/poznik/alterme/core/internal/webui"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		logger := slog.New(slog.NewJSONHandler(stdout, nil))
		if err := serve(args, logger); err != nil {
			logger.Error("core stopped", "err", err)
			return 1
		}
		return 0
	case "setup-code":
		return setupCode(args, stdout, stderr)
	case "version":
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "неизвестная команда %q; есть serve, setup-code, version\n", cmd)
		return 2
	}
}

func openStore(ctx context.Context, data string) (*store.Store, error) {
	if err := os.MkdirAll(data, 0o700); err != nil {
		return nil, err
	}
	return store.Open(ctx, filepath.Join(data, "core.db"))
}

// setupCode prints a new one-time owner code; the previous one stops working.
func setupCode(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("setup-code", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := fs.String("data", "/data", "core data directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx := context.Background()
	st, err := openStore(ctx, *data)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "база ядра: %v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	code, err := auth.NewService(st, auth.Config{}).IssueSetupCode(ctx)
	if errors.Is(err, auth.ErrOwnerExists) {
		_, _ = fmt.Fprintln(stderr, "владелец уже зарегистрирован, код не нужен")
		return 1
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "код: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, code)
	return 0
}

func serve(args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := fs.String("listen", ":8443", "HTTPS listen address")
	data := fs.String("data", "/data", "core data directory")
	hostnames := fs.String("hostnames", "", "comma-separated names and addresses the core is reached by")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	started := time.Now()

	st, err := openStore(ctx, *data)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	cert, err := tlscert.Ensure(filepath.Join(*data, "tls"), strings.Split(*hostnames, ","), started)
	if err != nil {
		return err
	}
	logger.Info("tls certificate", "sha256", cert.Fingerprint,
		"not_after", cert.NotAfter.UTC().Format(time.RFC3339), "issued", cert.Issued)

	svc := auth.NewService(st, auth.Config{})
	owner, err := svc.HasOwner(ctx)
	if err != nil {
		return err
	}
	if !owner {
		code, err := svc.IssueSetupCode(ctx)
		if err != nil {
			return err
		}
		logger.Info("setup code", "code", code, "cert_sha256", cert.Fingerprint,
			"hint", "откройте ядро по HTTPS и введите код; новый код — команда setup-code")
	}

	go pruneSessions(ctx, svc, logger)

	srv := &http.Server{
		Addr: *listen,
		Handler: server.New(server.Config{
			Version:   version,
			StartedAt: started,
			Web:       webui.FS(),
			Auth:      svc,
			Limiter:   auth.NewLimiter(time.Now),
			Logger:    logger,
		}),
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert.Certificate},
		},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// Browsers that refuse the self-signed certificate end handshakes
		// noisily; such messages go out at debug level, below the default.
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
	}

	errc := make(chan error, 1)
	go func() {
		logger.Info("core listening", "addr", *listen, "version", version)
		errc <- srv.ListenAndServeTLS("", "")
	}()

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	logger.Info("core shutting down")
	return srv.Shutdown(shutdownCtx)
}

func pruneSessions(ctx context.Context, svc *auth.Service, logger *slog.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := svc.PruneSessions(ctx); err != nil {
				logger.Warn("prune sessions", "err", err)
			} else if n > 0 {
				logger.Info("pruned sessions", "count", n)
			}
		}
	}
}
