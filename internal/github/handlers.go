// The github.pr.* and github.runs.* methods. github.repos.list is served by
// internal/project.
package github

import (
	"context"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Register registers the methods on r, each behind the GitHub switch. The project_id and
// session_id resolvers are the ones other modules set.
func (s *Service) Register(r *rpc.Router) {
	for _, name := range []string{
		"github.pr.list",
		"github.pr.get",
		"github.pr.create",
		"github.pr.review",
		"github.pr.merge",
		"github.pr.update_branch",
		"github.runs.list",
		"github.runs.get",
		"github.runs.rerun",
	} {
		r.Register(name, s.cfg.Features.Wrap(feature.GitHub, s.handleNotBuilt))
	}
}

// handleNotBuilt answers a method whose handler is not written yet.
func (s *Service) handleNotBuilt(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}
