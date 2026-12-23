package claudecode

import (
	"context"

	"github.com/shipafk/shipafk/internal/agent"
)

// detectCache holds what Detect remembers between calls.
type detectCache struct{}

// Detect finds the installation. It is not available yet.
func (a *Adapter) Detect(context.Context) (agent.Installation, error) {
	return agent.Installation{}, errNotBuilt
}

// AuthStatus reads the sign-in state. It is not available yet.
func (a *Adapter) AuthStatus(context.Context, agent.Env) (agent.AuthState, error) {
	return agent.AuthState{}, errNotBuilt
}

// LoginCommand is the interactive sign-in. It is not available yet and returns a command
// without Argv.
func (a *Adapter) LoginCommand(agent.Env) agent.Command {
	return agent.Command{}
}
