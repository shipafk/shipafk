// The default branch: brought up to date before the rebase and moved forward afterwards.
package landing

import "context"

// mergeState is what moving the default branch holds.
type mergeState struct{}

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{&s.mergeState, s.prepare, s.finish}
}

// prepare brings the default branch of l's project up to date.
func (s *Service) prepare(ctx context.Context, l Landing) (step, error) {
	return stop, errNotBuilt
}

// finish moves the default branch forward to the branch of l and pushes it.
func (s *Service) finish(ctx context.Context, l Landing) (step, error) {
	return stop, errNotBuilt
}
