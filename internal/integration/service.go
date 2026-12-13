package integration

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// manifestHolder is the manifest list the service serves. Reload swaps the whole slice
// with one atomic store, so a concurrent request sees the old list or the new one, never a
// mix. A stored slice is never modified.
type manifestHolder struct {
	list   atomic.Pointer[[]Manifest]
	reload sync.Mutex // one Reload at a time
}

// initManifests puts the configured manifests into the holder and makes every reader of
// ServiceConfig.Manifests (and Service.Manifests) read the holder.
func (s *Service) initManifests() {
	var first []Manifest
	if s.cfg.Manifests != nil {
		first = slices.Clone(s.cfg.Manifests())
	}
	s.held.list.Store(&first)
	s.cfg.Manifests = s.Manifests
}

// Manifests returns the manifests now served: the bundled and local ones as of the last
// Reload. Callers must not modify the result.
func (s *Service) Manifests() []Manifest { return *s.held.list.Load() }

// Reload re-runs Load over ServiceConfig.Embedded and <DataDir>/integrations and swaps the
// manifest list atomically. The state rows of an integration that is no longer loaded are
// dropped (terminals already open are not touched); the rows of a new or changed manifest
// are checked again now. Load logs one line per skipped invalid manifest.
func (s *Service) Reload(ctx context.Context) error {
	s.held.reload.Lock()
	defer s.held.reload.Unlock()
	old := map[string]Manifest{}
	for _, m := range s.Manifests() {
		old[m.ID] = m
	}
	next := Load(s.cfg.Embedded, s.cfg.DataDir, s.cfg.Logger)
	slices.SortFunc(next, func(a, b Manifest) int { return strings.Compare(a.ID, b.ID) })
	s.held.list.Store(&next)
	loaded := map[string]Manifest{}
	for _, m := range next {
		loaded[m.ID] = m
	}

	rows, err := s.cfg.Store.List(ctx)
	if err != nil {
		return err
	}
	gone := map[string]bool{}
	var due []State
	for _, st := range rows {
		m, ok := loaded[st.IntegrationID]
		switch prev, had := old[st.IntegrationID]; {
		case !ok:
			gone[st.IntegrationID] = true
		case !had || !reflect.DeepEqual(prev, m):
			due = append(due, st)
		}
	}
	for id := range gone {
		if err := s.cfg.Store.DeleteIntegration(ctx, id); err != nil {
			return err
		}
		s.cfg.Logger.Info("integration manifest is gone, its state was dropped", "integration", id)
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxChecks)
	for _, st := range due {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if _, err := s.refresh(ctx, loaded[st.IntegrationID], st.Scope, st.ScopeID, false); err != nil {
				s.cfg.Logger.Warn("integration status check failed", "integration", st.IntegrationID, "scope", st.Scope, "error", err)
			}
		}()
	}
	wg.Wait()
	return nil
}

// DeleteIntegration drops every state row of one integration, whatever its scope.
func (s *Store) DeleteIntegration(ctx context.Context, integrationID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM integration_state WHERE integration_id = ?`, integrationID); err != nil {
		return fmt.Errorf("integration: dropping state: %w", err)
	}
	return nil
}

// The control commands (the CLI talks to the daemon over its control socket) that list and
// reload the manifests.
const (
	CtlList   = "integration.list"
	CtlReload = "integration.reload"
)

// Listing is the result of both control commands: the manifests now served.
type Listing struct {
	Integrations []Listed `json:"integrations"`
}

// Listed is one manifest in a Listing.
type Listed struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
	// Install is whether the manifest has an install command for this operating system.
	Install bool `json:"install"`
}

// Listing returns the manifests now served, in id order.
func (s *Service) Listing() Listing {
	ms := slices.Clone(s.Manifests())
	slices.SortFunc(ms, func(a, b Manifest) int { return strings.Compare(a.ID, b.ID) })
	out := Listing{Integrations: make([]Listed, 0, len(ms))}
	for _, m := range ms {
		out.Integrations = append(out.Integrations, Listed{
			ID: m.ID, Name: m.Name, Category: m.Category, Install: len(m.Install[runtime.GOOS]) > 0,
		})
	}
	return out
}
