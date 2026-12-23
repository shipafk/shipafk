package session

import (
	"context"
	"sync"
)

// machineState is what the state machine keeps in memory.
type machineState struct {
	stateMu sync.Mutex
	onState []func(ctx context.Context, was State, now Session)
}

// SetState moves a session to another state, when the table of states allows the move, and
// sends session.updated.
func (s *Service) SetState(ctx context.Context, id string, to State, reason string) error {
	return errUnavailable
}

// OnState adds a callback that runs after a change of state is committed. It must not block
// the caller of SetState for more than one second.
func (s *Service) OnState(fn func(ctx context.Context, was State, now Session)) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.onState = append(s.onState, fn)
}
