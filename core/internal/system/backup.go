package system

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"

	"github.com/poznik/alterme/core/internal/docker"
)

var (
	subpathRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	filenameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

func checkWorkSubpath(subpath string) error {
	if !subpathRe.MatchString(subpath) {
		return fmt.Errorf("недопустимый рабочий каталог %q", subpath)
	}
	return nil
}

func checkWorkFilename(name string) error {
	if !filenameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("недопустимое имя файла %q", name)
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// PackVolume archives the contents of Docker volume volName into
// <backupsVolume>/<workSubpath>/<outFilename> as a gzip-compressed tar keeping
// numeric owners and permissions.
func (s *Supervisor) PackVolume(ctx context.Context, volName, workSubpath, outFilename string) error {
	if err := checkWorkSubpath(workSubpath); err != nil {
		return err
	}
	if err := checkWorkFilename(outFilename); err != nil {
		return err
	}
	return s.runHelper(ctx, "pack", container.CreateRequest{
		Config: &container.Config{
			Image:      PostgresImage.Ref(),
			User:       "0:0",
			Entrypoint: []string{"sh", "-c", `tar --numeric-owner -czf "/work/$1" -C /data . && chown 65532:65532 "/work/$1"`, "_", outFilename},
			Labels:     s.Labels("system", "backup-helper"),
		},
		HostConfig: &container.HostConfig{
			NetworkMode: "none",
			SecurityOpt: []string{"no-new-privileges"},
			Mounts: []mount.Mount{
				{Type: mount.TypeVolume, Source: volName, Target: "/data", ReadOnly: true},
				{Type: mount.TypeVolume, Source: s.BackupsVolume(), Target: "/work", VolumeOptions: &mount.VolumeOptions{Subpath: workSubpath}},
			},
		},
	})
}

// UnpackVolume creates volName if needed, clears any prior contents, and
// extracts <backupsVolume>/<workSubpath>/<inFilename> preserving numeric owners.
func (s *Supervisor) UnpackVolume(ctx context.Context, volName, workSubpath, inFilename string, volLabels map[string]string) error {
	if err := checkWorkSubpath(workSubpath); err != nil {
		return err
	}
	if err := checkWorkFilename(inFilename); err != nil {
		return err
	}
	if volLabels == nil {
		volLabels = s.Labels("system", "restore")
	}
	if err := s.cfg.Docker.VolumeCreate(ctx, volume.CreateRequest{Name: volName, Labels: volLabels}); err != nil {
		return err
	}
	return s.runHelper(ctx, "unpack", container.CreateRequest{
		Config: &container.Config{
			Image:      PostgresImage.Ref(),
			User:       "0:0",
			Entrypoint: []string{"sh", "-c", `find /data -mindepth 1 -delete && tar --numeric-owner -xzf "/work/$1" -C /data`, "_", inFilename},
			Labels:     s.Labels("system", "backup-helper"),
		},
		HostConfig: &container.HostConfig{
			NetworkMode: "none",
			SecurityOpt: []string{"no-new-privileges"},
			Mounts: []mount.Mount{
				{Type: mount.TypeVolume, Source: volName, Target: "/data"},
				{Type: mount.TypeVolume, Source: s.BackupsVolume(), Target: "/work", ReadOnly: true, VolumeOptions: &mount.VolumeOptions{Subpath: workSubpath}},
			},
		},
	})
}

// DumpDatabase runs pg_dump -Fc for dbName against pgHost into
// <backupsVolume>/<workSubpath>/<outFilename>.
func (s *Supervisor) DumpDatabase(ctx context.Context, pgHost, dbName, workSubpath, outFilename string) error {
	if err := checkWorkSubpath(workSubpath); err != nil {
		return err
	}
	if err := checkWorkFilename(outFilename); err != nil {
		return err
	}
	return s.runHelper(ctx, "pgdump", container.CreateRequest{
		Config: &container.Config{
			Image:      PostgresImage.Ref(),
			User:       "0:0",
			Entrypoint: []string{"sh", "-c", `set -e; PGPASSWORD=$(cat /pg/superuser-password) pg_dump -h "$1" -U postgres -Fc -f "/work/$2" "$3" && chown 65532:65532 "/work/$2"`, "_", pgHost, outFilename, dbName},
			Labels:     s.Labels("system", "backup-helper"),
		},
		HostConfig: &container.HostConfig{
			NetworkMode: container.NetworkMode(s.cfg.Install),
			SecurityOpt: []string{"no-new-privileges"},
			Mounts: []mount.Mount{
				{Type: mount.TypeVolume, Source: s.ContainerName("postgres-conf"), Target: "/pg", ReadOnly: true},
				{Type: mount.TypeVolume, Source: s.BackupsVolume(), Target: "/work", VolumeOptions: &mount.VolumeOptions{Subpath: workSubpath}},
			},
		},
	})
}

// RestoreDatabase runs pg_restore from <backupsVolume>/<workSubpath>/<inFilename>
// into dbName on pgHost.
func (s *Supervisor) RestoreDatabase(ctx context.Context, pgHost, dbName, workSubpath, inFilename string) error {
	if err := checkWorkSubpath(workSubpath); err != nil {
		return err
	}
	if err := checkWorkFilename(inFilename); err != nil {
		return err
	}
	return s.runHelper(ctx, "pgrestore", container.CreateRequest{
		Config: &container.Config{
			Image:      PostgresImage.Ref(),
			User:       "0:0",
			Entrypoint: []string{"sh", "-c", `set -e; PGPASSWORD=$(cat /pg/superuser-password) pg_restore -h "$1" -U postgres -d "$2" --no-privileges --exit-on-error "/work/$3"`, "_", pgHost, dbName, inFilename},
			Labels:     s.Labels("system", "backup-helper"),
		},
		HostConfig: &container.HostConfig{
			NetworkMode: container.NetworkMode(s.cfg.Install),
			SecurityOpt: []string{"no-new-privileges"},
			Mounts: []mount.Mount{
				{Type: mount.TypeVolume, Source: s.ContainerName("postgres-conf"), Target: "/pg", ReadOnly: true},
				{Type: mount.TypeVolume, Source: s.BackupsVolume(), Target: "/work", ReadOnly: true, VolumeOptions: &mount.VolumeOptions{Subpath: workSubpath}},
			},
		},
	})
}

func (s *Supervisor) runHelper(ctx context.Context, kind string, req container.CreateRequest) error {
	name := s.ContainerName("helper-" + kind + "-" + randomHex(4))
	if err := s.cfg.Docker.ContainerRemove(ctx, name, true); err != nil && !errors.Is(err, docker.ErrNotFound) {
		return err
	}
	if err := s.EnsureImage(ctx, PostgresImage.Ref()); err != nil {
		return err
	}
	if _, err := s.cfg.Docker.ContainerCreate(ctx, name, req); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer func() { _ = s.cfg.Docker.ContainerRemove(context.WithoutCancel(ctx), name, true) }()
	if err := s.cfg.Docker.ContainerStart(ctx, name); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	code, err := s.cfg.Docker.ContainerWait(ctx, name)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if code != 0 {
		return fmt.Errorf("%s: exit code %d", name, code)
	}
	return nil
}
