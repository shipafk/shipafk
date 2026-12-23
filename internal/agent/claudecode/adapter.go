// Package claudecode is the adapter for Claude Code (SPEC 3.8). It is the only code that
// knows that agent; everything else speaks the types of internal/agent.
package claudecode

import (
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
)

// id is the adapter id the bundled integration manifest names.
const id = "claude-code"

// What the sign-in service needs to keep members apart, without knowing this agent.
const (
	// ConfigDirVar is the variable that points the agent at a configuration folder.
	ConfigDirVar = "CLAUDE_CONFIG_DIR"
	// ConfigDirName is that folder inside a member's own directory.
	ConfigDirName = "claude"
	// MinVersion is the oldest version of the agent the adapter works with.
	MinVersion = minVersion
)

// errNotBuilt is the answer of every method that has no body yet.
var errNotBuilt = errors.New("claudecode: not available yet")

// Options is what an Adapter is built from. Every field may be left zero.
type Options struct {
	Home   string       // the daemon user's home folder; empty: the one the system reports
	Clock  clock.Clock  // nil: the real clock
	Logger *slog.Logger // nil: logs nowhere
}

// Adapter implements agent.AgentAdapter for Claude Code.
type Adapter struct {
	opts  Options
	cache detectCache
}

var _ agent.AgentAdapter = (*Adapter)(nil)

// New returns an Adapter.
func New(opts Options) *Adapter {
	if opts.Clock == nil {
		opts.Clock = clock.Real{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Adapter{opts: opts, cache: detectCache{}}
}

// ID is the adapter id.
func (a *Adapter) ID() string { return id }
