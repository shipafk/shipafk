// The env.* methods. The router has already checked the role, the access to the project and,
// for reveal, set, unset and restore, the device proof. No handler logs its params.
package env

import (
	"context"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Register registers the env.* methods on r, each behind the env switch. They all carry
// project_id, whose resolver the terminal module sets.
func (s *Service) Register(r *rpc.Router) {
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.cfg.Features.Wrap(feature.Env, h))
	}
	handle("env.files", s.handleFiles)
	handle("env.get", s.handleGet)
	handle("env.reveal", s.handleReveal)
	handle("env.set", s.handleSet)
	handle("env.unset", s.handleUnset)
	handle("env.history", s.handleHistory)
	handle("env.restore", s.handleRestore)
}

func (s *Service) handleFiles(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleGet(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleReveal(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleSet(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleUnset(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleHistory(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleRestore(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}
