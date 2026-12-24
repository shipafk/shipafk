// Every call of the GitHub command line goes through this file.
package github

import "context"

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{s.api}
}

// run runs the GitHub command line in dir as the member memberID and returns what it
// printed.
func (s *Service) run(ctx context.Context, memberID, dir string, args ...string) ([]byte, error) {
	return nil, errNotBuilt
}

// Connected returns nil when the member has connected GitHub, and otherwise why not.
func (s *Service) Connected(ctx context.Context, memberID string) error {
	return errNotBuilt
}

// api calls one endpoint of GitHub's API as the member memberID.
func (s *Service) api(ctx context.Context, memberID, dir, endpoint string, args ...string) ([]byte, error) {
	return s.run(ctx, memberID, dir, append([]string{"api", endpoint}, args...)...)
}
