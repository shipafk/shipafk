package gitops

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

// Clean reports whether the checkout in dir has no change, untracked files included.
func (s *Service) Clean(context.Context, string) (bool, error) {
	return false, errUnavailable
}

// status serves git.status.
func (s *Service) status(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// diff serves git.diff.
func (s *Service) diff(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}
