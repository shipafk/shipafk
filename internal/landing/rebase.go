// The rebase of a session's branch, and how it is undone.
package landing

import "context"

// rebaseState is what the rebase holds.
type rebaseState struct{}

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{&s.rebaseState, s.abort}
}

// Rebase puts the branch of l on top of the commit onto. With conflicts it returns the
// unmerged paths and leaves the rebase in progress.
func (s *Service) Rebase(ctx context.Context, l Landing, onto string) (conflicts []string, err error) {
	return nil, errNotBuilt
}

// abort ends the rebase of l and puts the branch back where it was.
func (s *Service) abort(ctx context.Context, l Landing) error {
	return errNotBuilt
}
