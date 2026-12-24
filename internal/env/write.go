package env

import (
	"context"
	"time"
)

// Version is one earlier content of an env file, without any value.
type Version struct {
	ID          string
	Time        time.Time
	Member      string // the display name of who made the change
	ChangedKeys []string
}

// Set gives key the value value in the file and returns the id of the version that keeps the
// earlier content. With applyToWorktrees the key is set in the sessions' copies too.
func (s *Service) Set(ctx context.Context, by Caller, projectID, path, key, value string, applyToWorktrees bool) (string, error) {
	return "", errNotBuilt
}

// Unset removes key from the file and returns the id of the version that keeps the earlier
// content.
func (s *Service) Unset(ctx context.Context, by Caller, projectID, path, key string, applyToWorktrees bool) (string, error) {
	return "", errNotBuilt
}

// History returns the kept versions of the file, the newest first.
func (s *Service) History(ctx context.Context, projectID, path string) ([]Version, error) {
	return nil, errNotBuilt
}

// Restore writes the content of an earlier version and returns the id of the new version.
func (s *Service) Restore(ctx context.Context, by Caller, projectID, path, versionID string) (string, error) {
	return "", errNotBuilt
}
