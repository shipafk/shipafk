package gitops

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

// stage serves git.stage.
func (s *Service) stage(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// unstage serves git.unstage.
func (s *Service) unstage(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// discard serves git.discard.
func (s *Service) discard(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// commit serves git.commit.
func (s *Service) commit(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}
