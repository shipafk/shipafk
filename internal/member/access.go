package member

import "context"

// Projects returns the ids of the projects the member may open.
func (s *Service) Projects(context.Context, string) ([]string, error) {
	return nil, errNotBuilt
}

// OnRemoved adds fn to the functions that run when a member is removed. Removal is not
// built yet, so fn is not kept and never runs.
func (s *Service) OnRemoved(func(ctx context.Context, memberID string)) {}
