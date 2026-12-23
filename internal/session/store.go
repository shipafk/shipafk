package session

import (
	"context"
	"sync"

	"github.com/shipafk/shipafk/internal/agent"
)

// storeState is what the rows and the event log keep in memory.
type storeState struct {
	eventMu sync.Mutex
	onEvent []func(ctx context.Context, s Session, seq int64, ev agent.Event)
}

// Get returns one session.
func (s *Service) Get(ctx context.Context, id string) (Session, error) {
	return Session{}, errUnavailable
}

// Active returns the sessions of a project that are not ended or failed; "" is every
// project.
func (s *Service) Active(ctx context.Context, projectID string) ([]Session, error) {
	return nil, errUnavailable
}

// Append stores an event under the session's next number and sends it, so that the stored
// order is the sent order.
func (s *Service) Append(ctx context.Context, id string, ev agent.Event) (int64, error) {
	return 0, errUnavailable
}

// Send sends an event that is never stored and has no number (assistant_delta).
func (s *Service) Send(ctx context.Context, id string, ev agent.Event) error {
	return errUnavailable
}

// OnEvent adds a callback that runs after an event is committed. It must not block the
// caller of Append for more than one second.
func (s *Service) OnEvent(fn func(ctx context.Context, s Session, seq int64, ev agent.Event)) {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.onEvent = append(s.onEvent, fn)
}
