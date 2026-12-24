package action

import (
	"context"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

// Run is one run of an action.
type Run struct {
	ID, ProjectID, ActionID, MemberID string
	Environment, Root, Commit         string
	State                             string // running, succeeded, failed or cancelled
	ExitCode                          *int
	TerminalID                        string
	StartedAt                         time.Time
	FinishedAt                        *time.Time
}

// Start records a run of r in root for the caller of by and opens its terminal. The caller
// has passed CheckProtected.
func (s *Service) Start(ctx context.Context, by rpc.Caller, r Resolved, projectID, root string) (Run, error) {
	return Run{}, errNotBuilt
}

// Cancel interrupts the run and closes its terminal if it does not end.
func (s *Service) Cancel(ctx context.Context, by rpc.Caller, runID string) error {
	return errNotBuilt
}

// Runs returns the recent runs of the project, of one action when actionID is not empty.
func (s *Service) Runs(ctx context.Context, projectID, actionID string) ([]Run, error) {
	return nil, errNotBuilt
}

// Recover marks the runs a restart of the server cut off as failed.
func (s *Service) Recover(ctx context.Context) error {
	return errNotBuilt
}

// target names the project of a run.
func (s *Service) target(ctx context.Context, runID string) (rpc.Target, error) {
	var t rpc.Target
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT project_id FROM action_runs WHERE id = ?`, runID).Scan(&t.ProjectID)
	return t, err
}
