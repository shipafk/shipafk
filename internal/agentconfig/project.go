package agentconfig

import "context"

// projectStore holds the files of a project, whose changes land like any other. It is not
// available yet.
type projectStore struct{}

func newProjectStore(*Config) store { return projectStore{} }

func (projectStore) list(context.Context, Target) ([]File, error) { return nil, errNotBuilt }

func (projectStore) read(context.Context, Target, ID) (string, string, error) {
	return "", "", errNotBuilt
}

func (projectStore) write(context.Context, Target, ID, string, *string) (Written, error) {
	return Written{}, errNotBuilt
}

func (projectStore) remove(context.Context, Target, ID) (*string, error) { return nil, errNotBuilt }
