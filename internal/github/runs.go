// Workflow runs: list, read and run again. The types are those of
// protocol/schema/github.json.
package github

import "context"

// Run is a workflow run in a list.
type Run struct {
	ID         int64   `json:"id"`
	Name       string  `json:"name"`
	Status     string  `json:"status"`
	Conclusion *string `json:"conclusion"`
}

// RunDetail is a workflow run with the tail of its log. Job and Step name what failed and
// are not sent to clients.
type RunDetail struct {
	Run
	LogTail *string `json:"log_tail"`
	Job     string  `json:"-"`
	Step    string  `json:"-"`
}

// ListRuns returns the workflow runs of a project; an empty branch means every branch.
func (s *Service) ListRuns(ctx context.Context, memberID, projectID, branch string) ([]Run, error) {
	return nil, errNotBuilt
}

// GetRun returns one workflow run of a project.
func (s *Service) GetRun(ctx context.Context, memberID, projectID string, runID int64) (RunDetail, error) {
	return RunDetail{}, errNotBuilt
}

// Rerun runs a workflow run again.
func (s *Service) Rerun(ctx context.Context, memberID, projectID string, runID int64) error {
	return errNotBuilt
}

// FixPrompt is what an agent is asked when a member wants it to fix a failed run. It is
// empty until runs are read.
func FixPrompt(run RunDetail) string {
	return ""
}
