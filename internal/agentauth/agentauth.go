// Package agentauth serves a member's sign-in to an agent: the agent.auth.* methods and
// the environment the member's agent processes run in. It speaks only to the adapter
// interface of internal/agent.
package agentauth

import (
	"context"
	"log/slog"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// serverError is the JSON-RPC code of a refused call.
const serverError = -32000

var errNotBuilt = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "Agent sign-in is not available on this server yet."}

// Config is what a Service is built from.
type Config struct {
	Adapter  agent.AgentAdapter
	Features *feature.Set // nil: every switch is off
	Logger   *slog.Logger // nil: logs nowhere
}

// Service is the sign-in service.
type Service struct {
	cfg Config
}

// New returns a Service.
func New(cfg Config) *Service {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Features == nil {
		cfg.Features = feature.New(nil, cfg.Logger)
	}
	return &Service{cfg: cfg}
}

// Register adds the agent.auth.* methods to r, behind the agent switch.
func (s *Service) Register(r *rpc.Router) {
	r.Register("agent.auth.status", s.cfg.Features.Wrap(feature.Agent, s.status))
	r.Register("agent.auth.login.start", s.cfg.Features.Wrap(feature.Agent, s.loginStart))
}

func (s *Service) status(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) loginStart(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

// MemberEnv is the environment of one member's agent processes. It is not available yet.
func (s *Service) MemberEnv(ctx context.Context, memberID string) (agent.Env, error) {
	return nil, errNotBuilt
}
