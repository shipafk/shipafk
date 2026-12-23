package claudecode

import "github.com/shipafk/shipafk/internal/agent"

// ConfigFiles lists the configuration files of one scope. It is not available yet and
// lists none.
func (a *Adapter) ConfigFiles(agent.Scope, string) []agent.ConfigFile {
	return nil
}
