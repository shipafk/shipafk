package agentconfig

import "context"

// globalStore holds the files of a member's own configuration folder. It is not available
// yet.
type globalStore struct{}

func newGlobalStore(*Config) store { return globalStore{} }

func (globalStore) list(context.Context, Target) ([]File, error) { return nil, errNotBuilt }

func (globalStore) read(context.Context, Target, ID) (string, string, error) {
	return "", "", errNotBuilt
}

func (globalStore) write(context.Context, Target, ID, string, *string) (Written, error) {
	return Written{}, errNotBuilt
}

func (globalStore) remove(context.Context, Target, ID) (*string, error) { return nil, errNotBuilt }
