// Updating the branch of a pull request.
package github

import (
	"context"

	"github.com/shipafk/shipafk/internal/landing"
)

// UpdateBranch rebases the branch of a session's pull request on the newest base.
func (s *Service) UpdateBranch(ctx context.Context, memberID, projectID string, number int) (landing.Landing, error) {
	return landing.Landing{}, errNotBuilt
}
