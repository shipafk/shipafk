package gitops

import (
	"context"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Identity returns the name and email of the member's commits.
func (s *Service) Identity(context.Context, string) (name, email string, err error) {
	return "", "", errUnavailable
}

// Runner returns a git runner that carries the member's GitHub credential helper.
func (s *Service) Runner(context.Context, string) (*git.Runner, error) {
	return nil, errUnavailable
}

// profileGet serves member.profile.get.
func (s *Service) profileGet(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// profileSet serves member.profile.set.
func (s *Service) profileSet(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}
