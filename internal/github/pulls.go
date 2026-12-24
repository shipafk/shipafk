// Pull requests: list, read, review and merge. The types are those of
// protocol/schema/github.json.
package github

import "context"

// Pull is a pull request in a list.
type Pull struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Head   string `json:"head"`
	Base   string `json:"base"`
	Author string `json:"author"`
	URL    string `json:"url"`
}

// PullDetail is a pull request with its checks, reviews and comments.
type PullDetail struct {
	Pull
	Body         string    `json:"body"`
	Checks       []Check   `json:"checks"`
	Reviews      []Review  `json:"reviews"`
	Comments     []Comment `json:"comments"`
	MergeMethods []string  `json:"merge_methods"`
}

// Check is one check of a pull request.
type Check struct {
	Name       string  `json:"name"`
	Status     string  `json:"status"`
	Conclusion *string `json:"conclusion"`
}

// Review is one review of a pull request.
type Review struct {
	Author string `json:"author"`
	State  string `json:"state"`
	Body   string `json:"body"`
}

// Comment is one comment on a pull request.
type Comment struct {
	Author string `json:"author"`
	Body   string `json:"body"`
	TS     int64  `json:"ts"`
}

// MergeResult is what a merge answers.
type MergeResult struct {
	Merged bool    `json:"merged"`
	SHA    *string `json:"sha"`
}

// ListPulls returns the pull requests of a project.
func (s *Service) ListPulls(ctx context.Context, memberID, projectID string) ([]Pull, error) {
	return nil, errNotBuilt
}

// GetPull returns one pull request of a project.
func (s *Service) GetPull(ctx context.Context, memberID, projectID string, number int) (PullDetail, error) {
	return PullDetail{}, errNotBuilt
}

// ReviewPull reviews a pull request; event is one of the schema's and body may be empty.
func (s *Service) ReviewPull(ctx context.Context, memberID, projectID string, number int, event, body string) error {
	return errNotBuilt
}

// MergePull merges a pull request with one of the schema's methods.
func (s *Service) MergePull(ctx context.Context, memberID, projectID string, number int, method string) (MergeResult, error) {
	return MergeResult{}, errNotBuilt
}
