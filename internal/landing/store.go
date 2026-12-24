// The rows of the landings table.
package landing

import "context"

// storeState is what the rows need beyond the database.
type storeState struct{}

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{&s.storeState, s.insert, s.get, s.list, s.move, s.next}
}

// insert adds l and returns it as stored.
func (s *Service) insert(ctx context.Context, l Landing) (Landing, error) {
	return Landing{}, errNotBuilt
}

// get returns one landing.
func (s *Service) get(ctx context.Context, id string) (Landing, error) {
	return Landing{}, errNotBuilt
}

// list returns the landings of a project.
func (s *Service) list(ctx context.Context, projectID string) ([]Landing, error) {
	return nil, errNotBuilt
}

// move takes a landing from the state from to the state to and stores detail.
func (s *Service) move(ctx context.Context, id, from, to string, detail Detail) error {
	return errNotBuilt
}

// next returns the first queued landing of a project, and false when there is none.
func (s *Service) next(ctx context.Context, projectID string) (Landing, bool, error) {
	return Landing{}, false, errNotBuilt
}
