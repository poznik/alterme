package instances

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/url"
	"strconv"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

const proxyKeySize = 32

func newProxyKey() []byte {
	key := make([]byte, proxyKeySize)
	_, _ = rand.Read(key)
	return key
}

// UIUpstream describes the signed HTTP route to a running instance.
type UIUpstream struct {
	ModuleID string
	URL      *url.URL
	Key      []byte
	Pages    []manifest.UIPage
}

// ResolveUI locates the instance's declared UI on the installation network.
func (m *Manager) ResolveUI(ctx context.Context, name string) (*UIUpstream, error) {
	if manifest.ValidInstanceName(name) != nil {
		return nil, nil
	}
	r, err := m.store.Instance(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sup, _ := m.sup.Status(componentName(name))
	if !uiRunning(r, sup.State) {
		return nil, nil
	}
	man, err := manifest.Parse(r.Manifest)
	if err != nil {
		return nil, err
	}
	if man.UI == nil {
		return nil, nil
	}
	host := m.sup.ContainerName(componentName(name))
	return &UIUpstream{
		ModuleID: man.ID,
		URL:      &url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(man.UI.Port))},
		Key:      r.ProxyKey,
		Pages:    man.UI.Pages,
	}, nil
}

func uiRunning(r store.Instance, state string) bool {
	return r.Phase == store.PhaseReady && r.Desired == store.DesiredRunning && len(r.ProxyKey) == proxyKeySize &&
		(state == system.StateRunning || state == system.StateStarting)
}

func publicUIPages(r store.Instance, man *manifest.Manifest, state string) []manifest.UIPage {
	if man.UI == nil || !uiRunning(r, state) {
		return nil
	}
	pages := make([]manifest.UIPage, 0, len(man.UI.Pages))
	for _, page := range man.UI.Pages {
		pages = append(pages, manifest.UIPage{Path: "/ui/" + r.Name + page.Path, Title: page.Title})
	}
	return pages
}
