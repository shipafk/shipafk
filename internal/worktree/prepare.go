package worktree

import "context"

// Prepare copies the worktree_include files into a new worktree and runs the project's
// setup command with env. A setup command that fails gives a warning, not an error.
func (s *Service) Prepare(ctx context.Context, p Project, t Tree, env []string) (warning string, err error) {
	return "", errUnavailable
}
