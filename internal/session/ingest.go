// The intake of the hook calls of the agents.
package session

import (
	"context"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/hook"
)

var _ hook.Handler = (*Service)(nil)

// Hook implements hook.Handler. It takes no event in yet, so every call gets the empty
// reply, with which a permission request is asked in the terminal. Only the start of an
// agent is noted, which the run of its session waits for.
func (s *Service) Hook(_ context.Context, sessionID string, ev agent.HookEvent) ([]byte, error) {
	if ev.Name == "SessionStart" {
		s.agentStarted(sessionID)
	}
	return nil, nil
}
