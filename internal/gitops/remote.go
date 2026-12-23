package gitops

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

// FastForward fetches and then moves branch of the main checkout r only forward.
func (s *Service) FastForward(context.Context, Root, string) error {
	return errUnavailable
}

// fetch serves git.fetch.
func (s *Service) fetch(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// pull serves git.pull.
func (s *Service) pull(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// push serves git.push.
func (s *Service) push(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}
