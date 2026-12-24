// The project's check command on the rebased code.
package landing

import "context"

// checkState is what the checks hold.
type checkState struct{}

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{&s.checkState, s.check}
}

// check runs the project's check command in the worktree of l.
func (s *Service) check(ctx context.Context, l Landing) (step, error) {
	return stop, errNotBuilt
}
