package agentconfig

import "github.com/shipafk/shipafk/internal/agent"

// Findings is what Validate noticed in a file it accepts.
type Findings struct {
	Changed  []string // the names of changed keys that an audit entry records
	Warnings []string
}

// Validate refuses a file that would break the agent. previous is the content the new one
// replaces, empty for a new file. It is not available yet and refuses every file.
func Validate(file ID, scope agent.Scope, previous, content string) (Findings, error) {
	return Findings{}, errNotBuilt
}
