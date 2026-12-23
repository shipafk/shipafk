package claudecode

import "github.com/shipafk/shipafk/internal/agent"

// Normalize turns one hook event into session events. It is not available yet.
func (a *Adapter) Normalize(agent.HookEvent) ([]agent.Event, *agent.ApprovalRequest, error) {
	return nil, nil, errNotBuilt
}
