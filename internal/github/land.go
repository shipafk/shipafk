// Landing by pull request: the mode "pr" of internal/landing.
package github

import (
	"context"

	"github.com/shipafk/shipafk/internal/landing"
)

// ModeName is the landing mode this package serves.
const ModeName = "pr"

// prMode lands an entry by opening a pull request.
type prMode struct{ s *Service }

var _ landing.Mode = prMode{}

// Land pushes the session's branch and opens its pull request.
func (m prMode) Land(ctx context.Context, l landing.Landing) (string, landing.Detail, error) {
	return "", landing.Detail{}, errNotBuilt
}

// Mode returns how entries of the mode ModeName are landed.
func (s *Service) Mode() landing.Mode { return prMode{s} }

// CreatePull opens the pull request of a session for the member memberID, with the title and
// body the member edited.
func (s *Service) CreatePull(ctx context.Context, sessionID, memberID, title, body string) (landing.Landing, error) {
	return landing.Landing{}, errNotBuilt
}

// Start begins to watch the open pull requests. The daemon calls it only with the GitHub
// switch on. There is nothing to watch yet.
func (s *Service) Start() error { return nil }

// Look makes the watcher look at a project's open pull requests at once. There is no watcher
// yet.
func (s *Service) Look(projectID string) {}

// Close stops the watcher and waits for it.
func (s *Service) Close() error { return nil }
