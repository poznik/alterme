package dockerproxy

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"
)

var (
	nameRe    = regexp.MustCompile(`^` + objName + `$`)
	imageIDRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// subpathRe: one plain directory name inside the volume, never "..".
	subpathRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

// Roles a container created through the proxy may have. The core and the
// proxy themselves are started by the install script, not through here.
var creatableRoles = map[string]bool{"system": true, "module": true}

func (p *Proxy) ownLabels(labels map[string]string) error {
	if labels[LabelInstall] != p.install {
		return forbid("нет метки %s=%s", LabelInstall, p.install)
	}
	return nil
}

func (p *Proxy) checkNetworkCreate(dec *json.Decoder) (any, error) {
	var req network.CreateRequest
	if err := decodeStrict(dec, &req); err != nil {
		return nil, err
	}
	switch {
	case !p.ownNetworkName(req.Name):
		return nil, forbid("имя сети %q — не этой установки", req.Name)
	case p.ownLabels(req.Labels) != nil:
		return nil, p.ownLabels(req.Labels)
	case req.Driver != "" && req.Driver != "bridge":
		return nil, forbid("драйвер сети %q не разрешён", req.Driver)
	case req.Scope != "" && req.Scope != "local":
		return nil, forbid("область сети %q не разрешена", req.Scope)
	case req.Ingress, req.ConfigOnly, req.ConfigFrom != nil:
		return nil, forbid("сеть swarm и сети-шаблоны не разрешены")
	case len(req.Options) > 0:
		return nil, forbid("опции сети не разрешены")
	case req.IPAM != nil:
		return nil, forbid("свои адреса сети не разрешены")
	}
	return req, nil
}

func (p *Proxy) checkNetworkConnect(ctx context.Context) func(*json.Decoder) (any, error) {
	return func(dec *json.Decoder) (any, error) {
		var req network.ConnectRequest
		if err := decodeStrict(dec, &req); err != nil {
			return nil, err
		}
		if !nameRe.MatchString(req.Container) {
			return nil, forbid("контейнер не указан")
		}
		if err := checkEndpoint(req.EndpointConfig); err != nil {
			return nil, err
		}
		if err := p.ownContainer(ctx, req.Container); err != nil {
			return nil, err
		}
		return req, nil
	}
}

func checkEndpoint(e *network.EndpointSettings) error {
	if e == nil {
		return nil
	}
	if len(e.DriverOpts) > 0 || e.IPAMConfig != nil || len(e.Links) > 0 {
		return forbid("настройки подключения к сети не разрешены")
	}
	return nil
}

func (p *Proxy) checkVolumeCreate(dec *json.Decoder) (any, error) {
	var req volume.CreateRequest
	if err := decodeStrict(dec, &req); err != nil {
		return nil, err
	}
	switch {
	case !p.ownName(req.Name):
		return nil, forbid("имя тома %q — не этой установки", req.Name)
	case p.ownLabels(req.Labels) != nil:
		return nil, p.ownLabels(req.Labels)
	case req.Driver != "" && req.Driver != "local":
		return nil, forbid("драйвер тома %q не разрешён", req.Driver)
	case len(req.DriverOpts) > 0:
		// local with type=none,o=bind mounts a host directory.
		return nil, forbid("опции тома не разрешены")
	case req.ClusterVolumeSpec != nil:
		return nil, forbid("тома swarm не разрешены")
	}
	return req, nil
}

func (p *Proxy) checkContainerCreate(dec *json.Decoder) (any, error) {
	var req container.CreateRequest
	if err := decodeStrict(dec, &req); err != nil {
		return nil, err
	}
	if req.Config == nil || req.HostConfig == nil {
		return nil, forbid("нет Config или HostConfig")
	}
	if err := p.checkConfig(req.Config); err != nil {
		return nil, err
	}
	if err := p.checkHostConfig(req.HostConfig); err != nil {
		return nil, err
	}
	if req.NetworkingConfig != nil {
		for name, e := range req.NetworkingConfig.EndpointsConfig {
			if !p.ownNetworkName(name) {
				return nil, forbid("сеть %q — не этой установки", name)
			}
			if err := checkEndpoint(e); err != nil {
				return nil, err
			}
		}
	}
	return req, nil
}

func (p *Proxy) checkConfig(c *container.Config) error {
	if err := p.ownLabels(c.Labels); err != nil {
		return err
	}
	if !creatableRoles[c.Labels[LabelRole]] {
		return forbid("роль %q не разрешена", c.Labels[LabelRole])
	}
	if !strings.Contains(c.Image, "@sha256:") && !imageIDRe.MatchString(c.Image) {
		return forbid("образ %q не закреплён хешем", c.Image)
	}
	if len(c.Volumes) > 0 {
		return forbid("анонимные тома не разрешены")
	}
	return nil
}

// allowedSecurityOpt lists the only SecurityOpt values a container may ask for.
var allowedSecurityOpt = map[string]bool{
	"no-new-privileges":      true,
	"no-new-privileges:true": true,
	"no-new-privileges=true": true,
}

func (p *Proxy) checkHostConfig(h *container.HostConfig) error {
	switch {
	case h.Privileged:
		return forbid("privileged не разрешён")
	case len(h.CapAdd) > 0:
		return forbid("CapAdd не разрешён")
	case len(h.Binds) > 0:
		return forbid("монтирование каталогов хоста не разрешено")
	case len(h.VolumesFrom) > 0:
		return forbid("VolumesFrom не разрешён")
	case h.VolumeDriver != "":
		return forbid("VolumeDriver не разрешён")
	case h.ContainerIDFile != "":
		return forbid("ContainerIDFile не разрешён")
	case len(h.PortBindings) > 0 || h.PublishAllPorts:
		return forbid("проброс портов не разрешён")
	case len(h.Links) > 0:
		return forbid("Links не разрешены")
	case len(h.Annotations) > 0:
		return forbid("Annotations не разрешены")
	case h.PidMode != "":
		return forbid("PidMode не разрешён")
	case h.UTSMode != "":
		return forbid("UTSMode не разрешён")
	case h.UsernsMode != "":
		return forbid("UsernsMode не разрешён")
	case h.Cgroup != "":
		return forbid("Cgroup не разрешён")
	case h.CgroupnsMode != "" && h.CgroupnsMode != "private":
		return forbid("CgroupnsMode %q не разрешён", h.CgroupnsMode)
	case h.IpcMode != "" && h.IpcMode != "private" && h.IpcMode != "none" && h.IpcMode != "shareable":
		return forbid("IpcMode %q не разрешён", h.IpcMode)
	case h.Runtime != "" && h.Runtime != "runc":
		return forbid("Runtime %q не разрешён", h.Runtime)
	case h.Isolation != "":
		return forbid("Isolation не разрешён")
	case len(h.Sysctls) > 0:
		return forbid("Sysctls не разрешены")
	case len(h.StorageOpt) > 0:
		return forbid("StorageOpt не разрешены")
	case h.MaskedPaths != nil || h.ReadonlyPaths != nil:
		// An empty list unmasks /proc and /sys paths.
		return forbid("MaskedPaths и ReadonlyPaths не разрешены")
	case h.OomScoreAdj < 0:
		return forbid("отрицательный OomScoreAdj не разрешён")
	case h.LogConfig.Type != "" && h.LogConfig.Type != "json-file" && h.LogConfig.Type != "local":
		return forbid("журнал %q не разрешён", h.LogConfig.Type)
	}
	for _, o := range h.SecurityOpt {
		if !allowedSecurityOpt[o] {
			return forbid("SecurityOpt %q не разрешён", o)
		}
	}
	if err := checkResources(&h.Resources); err != nil {
		return err
	}
	if nm := string(h.NetworkMode); nm != "" && nm != "none" && !p.ownNetworkName(nm) {
		return forbid("сеть %q — не этой установки", nm)
	}
	for _, m := range h.Mounts {
		if err := p.checkMount(m); err != nil {
			return err
		}
	}
	return nil
}

func checkResources(r *container.Resources) error {
	switch {
	case r.CgroupParent != "":
		return forbid("CgroupParent не разрешён")
	case len(r.Devices) > 0, len(r.DeviceCgroupRules) > 0, len(r.DeviceRequests) > 0:
		return forbid("устройства хоста не разрешены")
	case len(r.BlkioWeightDevice) > 0, len(r.BlkioDeviceReadBps) > 0, len(r.BlkioDeviceWriteBps) > 0,
		len(r.BlkioDeviceReadIOps) > 0, len(r.BlkioDeviceWriteIOps) > 0:
		return forbid("настройки дисков хоста не разрешены")
	case r.OomKillDisable != nil && *r.OomKillDisable:
		return forbid("OomKillDisable не разрешён")
	}
	return nil
}

func (p *Proxy) checkMount(m mount.Mount) error {
	if m.BindOptions != nil || m.ImageOptions != nil || m.ClusterOptions != nil {
		return forbid("монтирование %q не разрешено", m.Target)
	}
	switch m.Type {
	case mount.TypeVolume:
		if !p.ownName(m.Source) {
			return forbid("том %q — не этой установки", m.Source)
		}
		if m.VolumeOptions != nil && m.VolumeOptions.DriverConfig != nil {
			return forbid("драйвер тома в монтировании не разрешён")
		}
		if m.VolumeOptions != nil && m.VolumeOptions.Subpath != "" && !subpathRe.MatchString(m.VolumeOptions.Subpath) {
			return forbid("подкаталог тома %q не разрешён", m.VolumeOptions.Subpath)
		}
	case mount.TypeTmpfs:
		if m.Source != "" {
			return forbid("tmpfs с источником не разрешён")
		}
	default:
		return forbid("монтирование типа %q не разрешено", m.Type)
	}
	return nil
}
