// The landing.* methods. The router has already checked the role and the access to the
// project.
package landing

import (
	"context"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Register registers the landing methods on r, each behind the landing switch, and the
// landing_id scope resolver. The project_id and session_id resolvers are the ones the
// terminal module sets.
func (s *Service) Register(r *rpc.Router) {
	r.SetResolver("landing_id", s.target)
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.cfg.Features.Wrap(feature.Landing, h))
	}
	handle("landing.enqueue", s.handleEnqueue)
	handle("landing.list", s.handleList)
	handle("landing.cancel", s.handleCancel)
	handle("landing.retry", s.handleRetry)
	handle("landing.resolution.approve", s.handleApprove)
	handle("landing.continue", s.handleContinue)
}

// target names the project and the session of a landing. The session says who its member
// is.
func (s *Service) target(ctx context.Context, landingID string) (rpc.Target, error) {
	var t rpc.Target
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT s.project_id, s.id FROM landings l
		JOIN sessions s ON s.id = l.session_id WHERE l.id = ?`, landingID).Scan(&t.ProjectID, &t.SessionID)
	return t, err
}

// Enqueue puts the work of a session into its project's queue for the member memberID.
func (s *Service) Enqueue(ctx context.Context, sessionID, memberID string) (Landing, error) {
	return Landing{}, errNotBuilt
}

func (s *Service) handleEnqueue(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleList(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleCancel(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleRetry(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleApprove(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

func (s *Service) handleContinue(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}
