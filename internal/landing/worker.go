// The worker of each project's queue.
package landing

import "context"

// workerState is what the workers hold.
type workerState struct{}

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{&s.workerState, s.run}
}

// RegisterMode sets how entries of the mode name are landed.
func (s *Service) RegisterMode(name string, m Mode) {}

// OnLanded adds a function that is called after an entry has landed.
func (s *Service) OnLanded(fn func(ctx context.Context, l Landing)) {}

// Start takes up the entries an earlier run left. The daemon calls it only with the landing
// switch on.
func (s *Service) Start() error { return nil }

// Close stops the workers and waits for them.
func (s *Service) Close() error { return nil }

// run lands the queued entries of one project, one at a time.
func (s *Service) run(ctx context.Context, projectID string) {}
