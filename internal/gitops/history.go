package gitops

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

// history serves git.log.
func (s *Service) history(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// branches serves git.branches.
func (s *Service) branches(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// branchCreate serves git.branch.create.
func (s *Service) branchCreate(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// checkout serves git.checkout.
func (s *Service) checkout(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}
