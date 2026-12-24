package service

import (
	"context"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Running returns the services of the project that are running.
func (s *Service) Running(ctx context.Context, projectID string) ([]Service, error) {
	return nil, errNotBuilt
}

// List returns every service of the project, stopped and crashed ones included.
func (s *Service) List(ctx context.Context, projectID string) ([]Service, error) {
	return nil, errNotBuilt
}

// Start starts r in root for the caller of by, or returns it when it is running. The caller
// has passed the checks of action.Service.CheckProtected.
func (s *Service) Start(ctx context.Context, by rpc.Caller, r action.Resolved, projectID, root string) (Service, error) {
	return Service{}, errNotBuilt
}

// Stop stops the service of the action in root for good.
func (s *Service) Stop(ctx context.Context, by rpc.Caller, projectID, actionID, root string) (Service, error) {
	return Service{}, errNotBuilt
}

// Restart stops the service of r in root and starts it again.
func (s *Service) Restart(ctx context.Context, by rpc.Caller, r action.Resolved, projectID, root string) (Service, error) {
	return Service{}, errNotBuilt
}

// StopWorkdir stops the services of a folder that is removed.
func (s *Service) StopWorkdir(ctx context.Context, projectID, workdir string) error {
	return errNotBuilt
}

// Resume starts again the services that were running when the server stopped.
func (s *Service) Resume(ctx context.Context) error {
	return errNotBuilt
}
