package env

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

// File is one env file of a project's main checkout.
type File struct {
	Path        string   // relative to the main checkout
	Environment string   // the environment of the project file that uses it, or empty
	Protected   bool     // the environment is protected
	MinRole     rpc.Role // of the environment; zero when it sets none
	Tracked     bool     // git tracks the file
	Keys        int      // how many keys it holds
}

// MaskedEntry is one key of an env file with its value masked.
type MaskedEntry struct {
	Key, Masked, Comment string
	Flagged              bool
}

// Caller is who asks for a value or changes one, taken from the connection and never from
// the params.
type Caller struct {
	MemberID, DeviceID string
	Role               rpc.Role
}

// Mapping returns the env files of the project and what the project file says about each.
func (s *Service) Mapping(ctx context.Context, projectID string) ([]File, error) {
	return nil, errNotBuilt
}

// Secrets returns the values the masker hides for the project. It returns nil when it cannot
// tell, which is different from an empty slice: the masker then keeps what it had, and drops
// what it cannot mask.
func (s *Service) Secrets(ctx context.Context, projectID string) []string {
	return nil
}

// Get returns the entries of one file with the values masked.
func (s *Service) Get(ctx context.Context, projectID, path string) ([]MaskedEntry, error) {
	return nil, errNotBuilt
}

// Reveal returns one value to by, after the audit entry is written.
func (s *Service) Reveal(ctx context.Context, by Caller, projectID, path, key string) (string, error) {
	return "", errNotBuilt
}
