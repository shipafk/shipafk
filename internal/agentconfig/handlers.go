package agentconfig

import (
	"context"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Register adds the agent.config.* methods to r, behind the agent-config switch.
func (s *Service) Register(r *rpc.Router) {
	r.Register("agent.config.list", s.cfg.Features.Wrap(feature.AgentConfig, s.list))
	r.Register("agent.config.read", s.cfg.Features.Wrap(feature.AgentConfig, s.read))
	r.Register("agent.config.write", s.cfg.Features.Wrap(feature.AgentConfig, s.write))
	r.Register("agent.config.delete", s.cfg.Features.Wrap(feature.AgentConfig, s.remove))
}

// The four handlers are not available yet.

func (s *Service) list(context.Context, *rpc.Request) (any, error) { return nil, errNotBuilt }

func (s *Service) read(context.Context, *rpc.Request) (any, error) { return nil, errNotBuilt }

func (s *Service) write(context.Context, *rpc.Request) (any, error) { return nil, errNotBuilt }

func (s *Service) remove(context.Context, *rpc.Request) (any, error) { return nil, errNotBuilt }
