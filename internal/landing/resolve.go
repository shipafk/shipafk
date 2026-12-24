// Conflicts: the session's agent resolves them and the session's member approves.
package landing

import "context"

// resolveState is what a resolution holds.
type resolveState struct{}

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{&s.resolveState, s.resolve, s.approve}
}

// resolve asks the agent of l's session to resolve the conflicts.
func (s *Service) resolve(ctx context.Context, l Landing) (step, error) {
	return stop, errNotBuilt
}

// approve takes the member's answer to the resolution of l.
func (s *Service) approve(ctx context.Context, l Landing, approve bool) (step, error) {
	return stop, errNotBuilt
}
