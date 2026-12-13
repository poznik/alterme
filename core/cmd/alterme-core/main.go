// Command alterme-core runs the AlterMe control plane.
//
//	alterme-core [serve] [--listen :8443] [--ui-listen :8444] [--data /data]
//	             [--hostnames a,b] [--install alterme]
//	             [--docker unix:///run/alterme/proxy/docker.sock] [--run /run/alterme]
//	             [--backups /backups]
//	alterme-core gate [--data /data] [--run /run/alterme]
//	alterme-core setup-code [--data /data]
//	alterme-core restore --file <archive.tar> [--password-file <path>]
//	alterme-core docker-proxy [--install alterme] [--listen /run/alterme/proxy/docker.sock]
//	             [--docker /var/run/docker.sock]
//	alterme-core version
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/poznik/alterme/core/internal/auth"
	"github.com/poznik/alterme/core/internal/catalog"
	"github.com/poznik/alterme/core/internal/dlq"
	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/dockerproxy"
	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/gateui"
	"github.com/poznik/alterme/core/internal/instances"
	"github.com/poznik/alterme/core/internal/server"
	"github.com/poznik/alterme/core/internal/snapshot"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
	"github.com/poznik/alterme/core/internal/tlscert"
	"github.com/poznik/alterme/core/internal/uiproxy"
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
	case "gate":
		logger := slog.New(slog.NewJSONHandler(stdout, nil))
		if err := runGate(args, logger); err != nil {
			logger.Error("gate stopped", "err", err)
			return 1
		}
		return 0
	case "setup-code":
		return setupCode(args, stdout, stderr)
	case "restore":
		return restoreCmd(args, os.Stdin, stderr)
	case "docker-proxy":
		logger := slog.New(slog.NewJSONHandler(stdout, nil))
		if err := dockerProxy(args, logger); err != nil {
			logger.Error("docker proxy stopped", "err", err)
			return 1
		}
		return 0
	case "version":
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "неизвестная команда %q; есть serve, gate, setup-code, restore, docker-proxy, version\n", cmd)
		return 2
	}
}

func restoreCmd(args []string, stdin io.Reader, stderr io.Writer) int {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", "path to snapshot archive (.tar)")
	passwordFile := fs.String("password-file", "", "file containing snapshot password (default: read from stdin)")
	install := fs.String("install", "alterme", "installation name")
	data := fs.String("data", "/data", "core data directory")
	runDir := fs.String("run", "/run/alterme", "shared runtime directory")
	backupsDir := fs.String("backups", "/backups", "backups volume mount directory")
	dockerAddr := fs.String("docker", "unix:///run/alterme/proxy/docker.sock", "Docker socket proxy")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !validInstall(*install) {
		_, _ = fmt.Fprintf(stderr, "недопустимое имя установки %q\n", *install)
		return 2
	}
	var password string
	if *passwordFile != "" {
		b, err := os.ReadFile(*passwordFile)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "пароль снимков: %v\n", err)
			return 1
		}
		password = strings.TrimRight(string(b), "\r\n")
	} else {
		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			_, _ = fmt.Fprintf(stderr, "чтение пароля: %v\n", err)
			return 1
		}
		password = strings.TrimRight(line, "\r\n")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	if err := snapshot.Restore(ctx, snapshot.RestoreConfig{
		File:       *file,
		Password:   password,
		Install:    *install,
		Version:    version,
		DataDir:    *data,
		RunDir:     *runDir,
		BackupsDir: *backupsDir,
		DockerAddr: *dockerAddr,
		Logger:     logger,
	}); err != nil {
		_, _ = fmt.Fprintf(stderr, "восстановление: %v\n", err)
		return 1
	}
	return 0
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
	uiListen := fs.String("ui-listen", ":8444", "UI proxy HTTPS listen address; empty disables the UI proxy")
	uiPublicPort := fs.Int("ui-public-port", 0, "public port of the UI proxy (defaults to the --ui-listen port)")
	corePublicPort := fs.Int("core-public-port", 0, "public port of the core HTTPS server (defaults to the --listen port)")
	data := fs.String("data", "/data", "core data directory")
	hostnames := fs.String("hostnames", "", "comma-separated names and addresses the core is reached by")
	install := fs.String("install", "alterme", "installation name: the prefix of its containers, volumes and network")
	dockerAddr := fs.String("docker", "unix:///run/alterme/proxy/docker.sock", "Docker socket proxy; empty runs without system components")
	runDir := fs.String("run", "/run/alterme", "directory of the volumes shared with system components")
	backupsDir := fs.String("backups", "/backups", "directory of the backups and snapshots volume")
	catalogSrc := fs.String("catalog", catalog.DefaultURL, "catalog index URL (https: or file:)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !validInstall(*install) {
		return fmt.Errorf("install name %q: latin lowercase letters, digits and dashes", *install)
	}
	corePort := *corePublicPort
	if corePort <= 0 {
		corePort = parsePort(*listen, 8443)
	}
	uiPort := *uiPublicPort
	if uiPort <= 0 && *uiListen != "" {
		uiPort = parsePort(*uiListen, 8444)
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

	cat, err := catalog.New(ctx, catalog.Config{Source: *catalogSrc, Store: st, Logger: logger})
	if err != nil {
		return err
	}
	go cat.Run(ctx)

	opLock := &sync.Mutex{}
	var comps server.Components
	var insts server.Instances
	var installation server.Installation
	var dlqSvc server.DeadLetters
	var snapSup snapshot.Supervisor
	var pgHost string
	var gateComp *system.Gate
	var mgr *instances.Manager
	if *dockerAddr != "" {
		d, sup, nats, pg, gc, err := supervisor(*install, *dockerAddr, *runDir, st, logger)
		if err != nil {
			return err
		}
		defer nats.Close()
		mgr = instances.NewManager(instances.Config{
			Install:      *install,
			InstancesDir: filepath.Join(*runDir, "instances"),
			BackupsDir:   *backupsDir,
			OpLock:       opLock,
			Docker:       d,
			Store:        st,
			Supervisor:   sup,
			Bus:          nats,
			Postgres:     pg,
			Catalog:      cat,
			Logger:       logger,
		})
		dlqMgr := dlq.NewManager(dlq.Config{Bus: nats, Logger: logger})
		go sup.Run(ctx)
		go mgr.Run(ctx)
		go dlqMgr.Run(ctx)
		comps = sup
		insts = mgr
		installation = mgr
		dlqSvc = dlqMgr
		snapSup = sup
		pgHost = pg.Host()
		gateComp = gc
	}
	snapMgr := snapshot.NewManager(snapshot.Config{
		Install:    *install,
		Version:    version,
		BackupsDir: *backupsDir,
		PGHost:     pgHost,
		OpLock:     opLock,
		Store:      st,
		Supervisor: snapSup,
		Logger:     logger,
	})
	go snapMgr.Run(ctx)

	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert.Certificate},
	}
	srv := &http.Server{
		Addr: *listen,
		Handler: server.New(server.Config{
			Version:      version,
			StartedAt:    started,
			Web:          webui.FS(),
			Auth:         svc,
			Limiter:      auth.NewLimiter(time.Now),
			Logger:       logger,
			Components:   comps,
			Catalog:      cat,
			Instances:    insts,
			DeadLetters:  dlqSvc,
			Snapshots:    snapMgr,
			Installation: installation,
			UIPort:       uiPort,
		}),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// Browsers that refuse the self-signed certificate end handshakes
		// noisily; such messages go out at debug level, below the default.
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
	}

	var uiSrv *http.Server
	if *uiListen != "" {
		uiSrv = &http.Server{
			Addr: *uiListen,
			Handler: uiproxy.New(uiproxy.Config{
				Auth:     svc,
				CorePort: corePort,
				Logger:   logger,
				Resolve: func(rctx context.Context, name string) (uiproxy.Target, bool, error) {
					if name == "gate" && gateComp != nil {
						key, err := gateComp.ProxyKey(rctx)
						if err != nil {
							return uiproxy.Target{}, true, err
						}
						return uiproxy.Target{URL: gateComp.UpstreamURL(), Key: key}, true, nil
					}
					if mgr == nil {
						return uiproxy.Target{}, false, nil
					}
					upstream, err := mgr.ResolveUI(rctx, name)
					if upstream == nil {
						return uiproxy.Target{}, false, err
					}
					return uiproxy.Target{
						URL: upstream.URL, Key: upstream.Key, Pages: upstream.Pages,
						ModuleID: upstream.ModuleID, GateSpheres: mgr.GateSpheres,
					}, true, err
				},
			}),
			TLSConfig:         tlsCfg,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       2 * time.Minute,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
		}
	}

	errc := make(chan error, 2)
	go func() {
		logger.Info("core listening", "addr", *listen, "version", version)
		errc <- srv.ListenAndServeTLS("", "")
	}()
	if uiSrv != nil {
		go func() {
			logger.Info("ui proxy listening", "addr", *uiListen, "public_port", uiPort)
			errc <- uiSrv.ListenAndServeTLS("", "")
		}()
	}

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
	err = srv.Shutdown(shutdownCtx)
	if uiSrv != nil {
		if uerr := uiSrv.Shutdown(shutdownCtx); err == nil && !errors.Is(uerr, http.ErrServerClosed) {
			err = uerr
		}
	}
	return err
}

func parsePort(addr string, fallback int) int {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fallback
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 {
		return fallback
	}
	return p
}

func runGate(args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("gate", flag.ContinueOnError)
	data := fs.String("data", "/data", "gatekeeper data directory")
	runDir := fs.String("run", "/run/alterme", "gatekeeper runtime files directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return gate.Run(ctx, *data, *runDir, gateui.FS(), logger)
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

func validInstall(name string) bool {
	if name == "" || len(name) > 32 || name[0] == '-' {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// supervisor wires the system components of the installation.
func supervisor(install, dockerAddr, runDir string, st *store.Store, logger *slog.Logger) (*docker.Client, *system.Supervisor, *system.NATS, *system.Postgres, *system.Gate, error) {
	d, err := docker.New(dockerAddr)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	sup := system.New(system.Config{Install: install, Docker: d, Journal: st, Logger: logger})
	nats := system.NewNATS(sup, d, st, filepath.Join(runDir, "nats"))
	pg := system.NewPostgres(sup, st, filepath.Join(runDir, "postgres"))
	gc := system.NewGate(sup, nats, st, filepath.Join(runDir, "instances", "gate"), version)
	sup.Add(nats)
	sup.Add(pg)
	sup.Add(gc)
	return d, sup, nats, pg, gc, nil
}

// dockerProxy serves the Docker socket proxy of an installation.
func dockerProxy(args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("docker-proxy", flag.ContinueOnError)
	install := fs.String("install", "alterme", "installation name")
	listen := fs.String("listen", "/run/alterme/proxy/docker.sock", "unix socket the core connects to")
	dockerSock := fs.String("docker", "/var/run/docker.sock", "the Docker socket")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !validInstall(*install) {
		return fmt.Errorf("install name %q: latin lowercase letters, digits and dashes", *install)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	logger.Info("docker proxy listening", "socket", *listen, "install", *install, "version", version)
	return dockerproxy.New(*install, *dockerSock, logger).Serve(ctx, *listen)
}
