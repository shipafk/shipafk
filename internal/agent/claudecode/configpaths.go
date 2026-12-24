package claudecode

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/shipafk/shipafk/internal/agent"
)

// ConfigFolder is the configuration folder of an agent run with env: what env says, else
// what the daemon's own environment says, else the agent's folder in the user's home. An
// empty value counts as not set. It creates nothing.
func (a *Adapter) ConfigFolder(env agent.Env) (string, error) {
	dir := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, ConfigDirVar+"="); ok {
			dir = v
		}
	}
	if dir == "" {
		dir = os.Getenv(ConfigDirVar)
	}
	if dir == "" {
		home := a.opts.Home
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if !filepath.IsAbs(home) {
			return "", errors.New("claudecode: there is no home folder")
		}
		dir = filepath.Join(home, ".claude")
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("claudecode: the configuration folder is not an absolute path")
	}
	return filepath.Clean(dir), nil
}

// ConfigPath is where the file of a kind lives, relative to the configuration folder and
// with slashes. It answers false for a kind it has no file for, mcp included, and for a
// name that does not fit the kind.
func (a *Adapter) ConfigPath(kind, name string) (string, bool) {
	switch {
	case kind == "instructions" && name == "":
		return "CLAUDE.md", true
	case kind == "settings" && name == "":
		return "settings.json", true
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:`) {
		return "", false
	}
	switch kind {
	case "rule":
		return "rules/" + name + ".md", true
	case "skill":
		return "skills/" + name + "/SKILL.md", true
	case "command":
		return "commands/" + name + ".md", true
	case "agent":
		return "agents/" + name + ".md", true
	}
	return "", false
}
