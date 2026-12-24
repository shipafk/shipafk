// The action.* methods. The router has already checked the role and the access to the
// project. The proof of a protected action is the handler's, through CheckProtected.
package action

import (
	"context"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Register registers the action.* methods on r, each behind the actions switch, and the
// run_id scope resolver. The project_id and session_id resolvers are the ones the terminal
// module sets.
func (s *Service) Register(r *rpc.Router) {
	r.SetResolver("run_id", s.target)
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.cfg.Features.Wrap(feature.Actions, h))
	}
	handle("action.list", s.handleList)
	handle("action.run", s.handleRun)
	handle("action.cancel", s.handleCancel)
	handle("action.runs", s.handleRuns)
}

func (s *Service) handleList(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleRun(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleCancel(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleRuns(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}
