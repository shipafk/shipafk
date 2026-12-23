package claudecode

import "github.com/shipafk/shipafk/internal/agent"

// LaunchCommand starts a new session. It is not available yet and returns a command
// without Argv.
func (a *Adapter) LaunchCommand(agent.SessionSpec) agent.Command {
	return agent.Command{}
}

// ResumeCommand resumes a session. It is not available yet and returns a command without
// Argv.
func (a *Adapter) ResumeCommand(agent.SessionSpec) agent.Command {
	return agent.Command{}
}

// HookConfig lists the files to write before launch. It is not available yet and lists
// none.
func (a *Adapter) HookConfig(agent.SessionSpec) []agent.File {
	return nil
}
