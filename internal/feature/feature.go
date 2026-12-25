// Package feature holds the server's feature switches. A switch is off unless config.json
// names it, but a hosted server whose config.json names none has every switch on. The daemon
// reads the list once, at start.
package feature

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/rpc"
)

// Key names one switch.
type Key string

// The switches this program knows.
const (
	Agent       = Key("agent:claude-code")
	Sessions    = Key("sessions")
	Git         = Key("git")
	Landing     = Key("landing")
	GitHub      = Key("github")
	Env         = Key("env")
	Actions     = Key("actions")
	Connect     = Key("connect")
	AgentConfig = Key("agent-config")
	Preview     = Key("preview")
	DB          = Key("db")
	Teams       = Key("teams")
	Audit       = Key("audit")
)

// serverError is the JSON-RPC code of a refused call.
const serverError = -32000

var errOff = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This feature is turned off on this server."}

// Known returns every switch of this program.
func Known() []Key {
	return []Key{Agent, Sessions, Git, Landing, GitHub, Env, Actions, Connect, AgentConfig, Preview, DB, Teams, Audit}
}

// Set is the switches that are on. It never changes after New, so it is safe for
// concurrent use.
type Set struct {
	on map[Key]bool
}

// New turns on the switches names lists. Names are trimmed and duplicates collapse; a name
// this program does not know is logged once and ignored, so a config.json written for a
// newer program still starts an older one.
func New(names []string, log *slog.Logger) *Set {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	known := Known()
	s := &Set{on: map[Key]bool{}}
	seen := map[Key]bool{}
	for _, n := range names {
		k := Key(strings.TrimSpace(n))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		if !slices.Contains(known, k) {
			log.Warn("unknown feature switch ignored", "name", string(k))
			continue
		}
		s.on[k] = true
	}
	return s
}

// On reports whether switch k is on.
func (s *Set) On(k Key) bool { return s.on[k] }

// Names returns the switches that are on, sorted. It is never nil.
func (s *Set) Names() []string {
	out := make([]string, 0, len(s.on))
	for k := range s.on {
		out = append(out, string(k))
	}
	slices.Sort(out)
	return out
}

// Wrap returns h when switch k is on, else a handler that answers "unavailable" and never
// calls h.
func (s *Set) Wrap(k Key, h rpc.Handler) rpc.Handler {
	if s.On(k) {
		return h
	}
	return func(context.Context, *rpc.Request) (any, error) { return nil, errOff }
}
