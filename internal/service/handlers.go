// The service.* methods. The router has already checked the role, the access to the project
// and the root. The proof of a protected action is the handler's, through
// action.Service.CheckProtected.
package service

import (
	"context"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Register registers the service.* methods on r, each behind the actions switch. The
// project_id and session_id resolvers are the ones the terminal module sets.
func (s *Service) Register(r *rpc.Router) {
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.sup.cfg.Features.Wrap(feature.Actions, h))
	}
	handle("service.list", s.handleList)
	handle("service.start", s.handleStart)
	handle("service.stop", s.handleStop)
	handle("service.restart", s.handleRestart)
}

func (s *Service) handleList(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleStart(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleStop(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleRestart(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}
