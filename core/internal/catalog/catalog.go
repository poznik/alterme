// Package catalog loads the module catalog index from an HTTPS or file source,
// validates it against the catalog schema, keeps the last good copy in SQLite
// and refreshes it periodically. See docs/core-instances.md.
package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
)

// DefaultURL is the official catalog index.
const DefaultURL = "https://raw.githubusercontent.com/poznik/alterme/main/catalog/index.json"

const (
	refreshEvery = 6 * time.Hour
	maxIndexSize = 8 << 20
)

// Store is what the catalog needs of the core database.
type Store interface {
	CatalogIndex(ctx context.Context) (store.CatalogIndex, error)
	PutCatalogIndex(ctx context.Context, c store.CatalogIndex) error
	SetCatalogError(ctx context.Context, source, msg string, at time.Time) error
}

// Config configures a Service.
type Config struct {
	Source string
	Store  Store
	Client *http.Client
	Logger *slog.Logger
	Now    func() time.Time
}

// ModuleSummary is one module entry in GET /api/catalog.
type ModuleSummary struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Summary  string   `json:"summary"`
	Kind     string   `json:"kind"`
	Versions []string `json:"versions"`
}

// Snapshot is the state of the catalog as returned by GET /api/catalog.
type Snapshot struct {
	Source    string          `json:"source"`
	FetchedAt *time.Time      `json:"fetched_at,omitempty"`
	Error     string          `json:"error,omitempty"`
	Modules   []ModuleSummary `json:"modules"`
}

// Service keeps the catalog index loaded and fresh.
type Service struct {
	source string
	store  Store
	client *http.Client
	logger *slog.Logger
	now    func() time.Time

	fetch sync.Mutex // one refresh at a time

	mu        sync.RWMutex
	index     *manifest.Index
	fetchedAt *time.Time
	lastErr   string
}

// New returns a catalog service and loads any cached index from the store.
func New(ctx context.Context, cfg Config) (*Service, error) {
	if cfg.Source == "" {
		cfg.Source = DefaultURL
	}
	if err := validateSource(cfg.Source); err != nil {
		return nil, err
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &Service{
		source: cfg.Source,
		store:  cfg.Store,
		client: cfg.Client,
		logger: cfg.Logger,
		now:    cfg.Now,
	}
	if cfg.Store != nil {
		c, err := cfg.Store.CatalogIndex(ctx)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			s.lastErr = c.Error
			if len(c.Body) > 0 {
				if idx, perr := manifest.ParseIndex(c.Body); perr == nil {
					s.index = idx
					t := c.FetchedAt.UTC()
					s.fetchedAt = &t
				} else {
					s.logger.Warn("stored catalog index invalid", "err", perr)
				}
			}
		}
	}
	return s, nil
}

func validateSource(src string) error {
	u, err := url.Parse(src)
	if err != nil {
		return fmt.Errorf("catalog: источник %q: %w", src, err)
	}
	switch u.Scheme {
	case "https":
		if u.Host == "" {
			return fmt.Errorf("catalog: источник %q: не указан адрес", src)
		}
	case "file":
		if u.Path == "" {
			return fmt.Errorf("catalog: источник %q: не указан путь", src)
		}
	default:
		return fmt.Errorf("catalog: источник %q: поддерживаются только https и file", src)
	}
	return nil
}

// Run refreshes the catalog on startup and every 6 hours until ctx ends.
func (s *Service) Run(ctx context.Context) {
	if err := s.Refresh(ctx); err != nil && ctx.Err() == nil {
		s.logger.Warn("catalog refresh failed", "source", s.source, "err", err)
	}
	t := time.NewTicker(refreshEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Refresh(ctx); err != nil && ctx.Err() == nil {
				s.logger.Warn("catalog refresh failed", "source", s.source, "err", err)
			}
		}
	}
}

// Refresh fetches, validates and stores the catalog index. On error the
// previous good index stays in place and the error is recorded.
func (s *Service) Refresh(ctx context.Context) error {
	s.fetch.Lock()
	defer s.fetch.Unlock()

	now := s.now().UTC()
	body, err := s.load(ctx)
	if err != nil {
		s.recordError(ctx, err.Error(), now)
		return err
	}
	idx, err := manifest.ParseIndex(body)
	if err != nil {
		s.recordError(ctx, err.Error(), now)
		return err
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	if s.store != nil {
		if err := s.store.PutCatalogIndex(ctx, store.CatalogIndex{
			Source:    s.source,
			Body:      body,
			SHA256:    hash,
			FetchedAt: now,
		}); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.index = idx
	t := now
	s.fetchedAt = &t
	s.lastErr = ""
	s.mu.Unlock()
	return nil
}

func (s *Service) recordError(ctx context.Context, msg string, at time.Time) {
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
	if s.store != nil {
		if err := s.store.SetCatalogError(context.WithoutCancel(ctx), s.source, msg, at); err != nil {
			s.logger.Warn("catalog error not saved", "err", err)
		}
	}
}

func (s *Service) load(ctx context.Context) ([]byte, error) {
	u, err := url.Parse(s.source)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "file":
		f, err := os.Open(u.Path)
		if err != nil {
			return nil, fmt.Errorf("не удалось открыть каталог: %w", err)
		}
		defer func() { _ = f.Close() }()
		return readLimited(f)
	case "https":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.source, nil)
		if err != nil {
			return nil, err
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("не удалось загрузить каталог: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("каталог вернул HTTP %d", resp.StatusCode)
		}
		return readLimited(resp.Body)
	default:
		return nil, fmt.Errorf("неподдерживаемая схема %q", u.Scheme)
	}
}

func readLimited(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxIndexSize+1))
	if err != nil {
		return nil, fmt.Errorf("ошибка чтения каталога: %w", err)
	}
	if len(b) > maxIndexSize {
		return nil, fmt.Errorf("индекс каталога больше %d байт", maxIndexSize)
	}
	return b, nil
}

// Snapshot returns the current catalog state for the API.
func (s *Service) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	snap := Snapshot{
		Source:  s.source,
		Error:   s.lastErr,
		Modules: []ModuleSummary{},
	}
	if s.fetchedAt != nil {
		t := *s.fetchedAt
		snap.FetchedAt = &t
	}
	if s.index == nil {
		return snap
	}
	byID := map[string][]*manifest.Manifest{}
	for _, m := range s.index.Modules {
		byID[m.ID] = append(byID[m.ID], m)
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		list := byID[id]
		sort.Slice(list, func(i, j int) bool {
			cmp, err := manifest.CompareSemver(list[i].Version, list[j].Version)
			if err != nil {
				return list[i].Version > list[j].Version
			}
			return cmp > 0
		})
		versions := make([]string, len(list))
		for i, m := range list {
			versions[i] = m.Version
		}
		latest := list[0]
		snap.Modules = append(snap.Modules, ModuleSummary{
			ID:       latest.ID,
			Name:     latest.Name,
			Summary:  latest.Summary,
			Kind:     latest.Kind,
			Versions: versions,
		})
	}
	return snap
}

// Find returns a module manifest by id and version from the loaded index.
func (s *Service) Find(id, version string) (*manifest.Manifest, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.index == nil {
		return nil, false
	}
	return s.index.Find(id, version)
}

// Versions returns all manifests for id sorted newest-first by semver.
func (s *Service) Versions(id string) []*manifest.Manifest {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.index == nil {
		return nil
	}
	var out []*manifest.Manifest
	for _, m := range s.index.Modules {
		if m.ID == id {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		cmp, err := manifest.CompareSemver(out[i].Version, out[j].Version)
		if err != nil {
			return out[i].Version > out[j].Version
		}
		return cmp > 0
	})
	return out
}
