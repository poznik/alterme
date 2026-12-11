//go:build docker

package system_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"

	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/dockerproxy"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

func TestBackupVolumeAndDatabaseThroughProxy(t *testing.T) {
	sock := os.Getenv("DOCKER_SOCKET")
	if sock == "" {
		sock = "/var/run/docker.sock"
	}
	if _, err := os.Stat(sock); err != nil {
		t.Skipf("no Docker socket: %v", err)
	}
	raw, err := docker.New("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}

	const install = "alterme-backuptest"
	listen := filepath.Join(t.TempDir(), "proxy.sock")
	ctx, cancel := context.WithCancel(context.Background())
	p := dockerproxy.New(install, sock, slog.New(slog.DiscardHandler))
	done := make(chan struct{})
	go func() { _ = p.Serve(ctx, listen); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	proxyClient, err := docker.New("unix://" + listen)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if err := proxyClient.Ping(ctx); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	sup := system.New(system.Config{
		Install: install,
		Docker:  proxyClient,
		Journal: st,
		Logger:  slog.New(slog.DiscardHandler),
	})

	dataVol := install + "-data"
	backupsVol := sup.BackupsVolume()
	pgConfVol := install + "-postgres-conf"
	pgVol := install + "-postgres"
	pgName := sup.ContainerName("postgres")
	labels := sup.Labels("system", "backup-test")

	cleanup := func() {
		bg := context.Background()
		list, _ := raw.ContainerList(bg, map[string]string{dockerproxy.LabelInstall: install})
		for _, c := range list {
			_ = raw.ContainerRemove(bg, c.ID, true)
		}
		for _, v := range []string{dataVol, backupsVol, pgConfVol, pgVol} {
			_ = raw.VolumeRemove(bg, v)
		}
	}
	cleanup()
	t.Cleanup(cleanup)

	if err := sup.EnsureImage(ctx, system.PostgresImage.Ref()); err != nil {
		t.Fatal(err)
	}
	if _, err := proxyClient.NetworkInspect(ctx, install); err != nil {
		if err := proxyClient.NetworkCreate(ctx, network.CreateRequest{
			Name: install, Driver: "bridge", Internal: true, Labels: labels,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []string{dataVol, backupsVol, pgConfVol, pgVol} {
		if err := proxyClient.VolumeCreate(ctx, volume.CreateRequest{Name: v, Labels: labels}); err != nil {
			t.Fatal(err)
		}
	}

	runPgScript := func(net, script string, mounts ...mount.Mount) {
		t.Helper()
		cname := install + "-testscript"
		_ = proxyClient.ContainerRemove(ctx, cname, true)
		if _, err := proxyClient.ContainerCreate(ctx, cname, container.CreateRequest{
			Config: &container.Config{
				Image:      system.PostgresImage.Ref(),
				User:       "0:0",
				Entrypoint: []string{"sh", "-c", script},
				Labels:     labels,
			},
			HostConfig: &container.HostConfig{
				NetworkMode: container.NetworkMode(net),
				SecurityOpt: []string{"no-new-privileges"},
				Mounts:      mounts,
			},
		}); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxyClient.ContainerRemove(context.Background(), cname, true) }()
		if err := proxyClient.ContainerStart(ctx, cname); err != nil {
			t.Fatal(err)
		}
		code, err := proxyClient.ContainerWait(ctx, cname)
		if err != nil || code != 0 {
			t.Fatalf("script %q failed: code=%d err=%v", script, code, err)
		}
	}

	// Create work subdirs inside backups volume (as core does on /backups).
	runPgScript("none",
		`mkdir -p /backups/work-vol1 /backups/work-db1 && chown -R 65532:65532 /backups`,
		mount.Mount{Type: mount.TypeVolume, Source: backupsVol, Target: "/backups"},
	)

	// Seed volume with a normal file, a dotfile, and numeric owner 65532:65532.
	runPgScript("none",
		`mkdir -p /data/sub && printf 'hello' >/data/sub/f.txt && printf 'dot' >/data/.hidden && chown -R 65532:65532 /data`,
		mount.Mount{Type: mount.TypeVolume, Source: dataVol, Target: "/data"},
	)

	if err := sup.PackVolume(ctx, dataVol, "work-vol1", "vol.tar.gz"); err != nil {
		t.Fatalf("PackVolume: %v", err)
	}

	// Mutate volume: delete f.txt and add extra stale file, then restore.
	runPgScript("none",
		`rm -rf /data/sub && printf 'stale' >/data/stale.txt`,
		mount.Mount{Type: mount.TypeVolume, Source: dataVol, Target: "/data"},
	)
	if err := sup.UnpackVolume(ctx, dataVol, "work-vol1", "vol.tar.gz", labels); err != nil {
		t.Fatalf("UnpackVolume: %v", err)
	}
	runPgScript("none",
		`test "$(cat /data/sub/f.txt)" = "hello" && test "$(cat /data/.hidden)" = "dot" && test ! -e /data/stale.txt && test "$(stat -c '%u:%g' /data/sub/f.txt)" = "65532:65532"`,
		mount.Mount{Type: mount.TypeVolume, Source: dataVol, Target: "/data", ReadOnly: true},
	)

	// Start Postgres through proxy and test DumpDatabase + RestoreDatabase.
	runPgScript("none",
		`printf 'test-pg-pass' >/pg/superuser-password && chmod 0644 /pg/superuser-password`,
		mount.Mount{Type: mount.TypeVolume, Source: pgConfVol, Target: "/pg"},
	)
	pg := system.NewPostgres(sup, st, "")
	spec := pg.Spec()
	spec.Config.Image = system.PostgresImage.Ref()
	spec.Config.Labels = sup.Labels("system", "postgres")
	if _, err := proxyClient.ContainerCreate(ctx, pgName, spec); err != nil {
		t.Fatal(err)
	}
	if err := proxyClient.ContainerStart(ctx, pgName); err != nil {
		t.Fatal(err)
	}

	// Wait for Postgres and create mod_demo with vector/pg_trgm and sample data.
	runPgScript(install,
		`until PGPASSWORD=test-pg-pass pg_isready -h `+pgName+` -U postgres >/dev/null 2>&1; do sleep 0.2; done
		 PGPASSWORD=test-pg-pass psql -h `+pgName+` -U postgres -v ON_ERROR_STOP=1 <<'SQL'
CREATE ROLE mod_demo LOGIN PASSWORD 'modpass';
CREATE DATABASE mod_demo OWNER mod_demo;
\c mod_demo
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE TABLE notes (id text PRIMARY KEY, body text NOT NULL);
ALTER TABLE notes OWNER TO mod_demo;
INSERT INTO notes VALUES ('n1', 'hello');
SQL`,
	)

	if err := sup.DumpDatabase(ctx, pgName, "mod_demo", "work-db1", "demo.dump"); err != nil {
		t.Fatalf("DumpDatabase: %v", err)
	}

	// Drop and recreate mod_demo cleanly (just like ensureDatabase does on rollback/restore).
	runPgScript(install,
		`PGPASSWORD=test-pg-pass psql -h `+pgName+` -U postgres -v ON_ERROR_STOP=1 <<'SQL'
DROP DATABASE mod_demo WITH (FORCE);
CREATE DATABASE mod_demo OWNER mod_demo;
\c mod_demo
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
SQL`,
	)

	if err := sup.RestoreDatabase(ctx, pgName, "mod_demo", "work-db1", "demo.dump"); err != nil {
		t.Fatalf("RestoreDatabase: %v", err)
	}

	runPgScript(install,
		`got=$(PGPASSWORD=modpass psql -h `+pgName+` -U mod_demo -d mod_demo -tAc "SELECT body FROM notes WHERE id='n1'")
		 test "$got" = "hello"`,
	)
}
