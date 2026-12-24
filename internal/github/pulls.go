// Pull requests: list, read, review and merge. The types are those of
// protocol/schema/github.json.
package github

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
)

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

const (
	maxPulls = 100
	// maxPullResult is one control frame (PROTOCOL 5) minus the JSON-RPC envelope around
	// the result. It is below 64 KiB, so the bodies of an answer are below that too.
	maxPullResult = 65514 - 256
	// pullCutMark ends a body that was cut.
	pullCutMark = "…"

	pullListFields = "number,title,state,headRefName,baseRefName,author,url"
	pullViewFields = pullListFields + ",body,statusCheckRollup,reviews,comments,headRefOid"
)

var (
	errPullNumber  = pullError("invalid_argument", "This is not a pull request number.")
	errReviewEvent = pullError("invalid_argument", "A review is a comment, an approval or a request for changes.")
	errReviewBody  = pullError("invalid_argument", "Write what you want to say.")
	errMergeMethod = pullError("invalid_argument", "The merge method is merge, squash or rebase.")
	errUnseenPull  = pullError("conflict", "Open this pull request again before you merge it.")
	errHeadChanged = pullError("conflict", "This pull request has new commits. Look at them before you merge.")
	errPullAnswer  = pullError("unavailable", "GitHub sent an answer that could not be read. Try again.")
)

func pullError(code, message string) *rpc.Error {
	return &rpc.Error{Code: -32000, DataCode: code, Message: message}
}

// pullGH is the access to GitHub for one member in one project.
type pullGH struct {
	// run runs the command line; stdin is nil when the command reads nothing.
	run func(ctx context.Context, stdin []byte, args ...string) ([]byte, error)
	// api calls one endpoint of GitHub's API.
	api func(ctx context.Context, endpoint string) ([]byte, error)
}

func (s *Service) pullGH(ctx context.Context, memberID, projectID string) (pullGH, error) {
	p, err := s.cfg.Projects(ctx, projectID)
	if err != nil {
		return pullGH{}, err
	}
	return pullGH{
		run: func(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
			return s.runInput(ctx, memberID, p.Dir, stdin, args...)
		},
		api: func(ctx context.Context, endpoint string) ([]byte, error) {
			return s.api(ctx, memberID, p.Dir, endpoint)
		},
	}, nil
}

// seenKey names one pull request as one member of one server sees it.
type seenKey struct {
	s                   *Service
	memberID, projectID string
	number              int
}

// seenHeads maps a seenKey to the head commit the member was last shown. It is empty after
// a restart, and a merge then asks the member to open the pull request again.
var seenHeads sync.Map

// ListPulls returns the pull requests of a project.
func (s *Service) ListPulls(ctx context.Context, memberID, projectID string) ([]Pull, error) {
	gh, err := s.pullGH(ctx, memberID, projectID)
	if err != nil {
		return nil, err
	}
	return listPulls(ctx, gh)
}

// GetPull returns one pull request of a project.
func (s *Service) GetPull(ctx context.Context, memberID, projectID string, number int) (PullDetail, error) {
	if number < 1 {
		return PullDetail{}, errPullNumber
	}
	gh, err := s.pullGH(ctx, memberID, projectID)
	if err != nil {
		return PullDetail{}, err
	}
	detail, head, err := getPull(ctx, gh, number)
	if err != nil {
		return PullDetail{}, err
	}
	seenHeads.Store(seenKey{s, memberID, projectID, number}, head)
	return detail, nil
}

// ReviewPull reviews a pull request; event is one of the schema's and body may be empty.
func (s *Service) ReviewPull(ctx context.Context, memberID, projectID string, number int, event, body string) error {
	gh, err := s.pullGH(ctx, memberID, projectID)
	if err != nil {
		return err
	}
	return reviewPull(ctx, gh, number, event, body)
}

// MergePull merges a pull request with one of the schema's methods.
func (s *Service) MergePull(ctx context.Context, memberID, projectID string, number int, method string) (MergeResult, error) {
	gh, err := s.pullGH(ctx, memberID, projectID)
	if err != nil {
		return MergeResult{}, err
	}
	head, _ := seenHeads.Load(seenKey{s, memberID, projectID, number})
	sha, _ := head.(string)
	return mergePull(ctx, gh, number, method, sha)
}

type ghPullActor struct {
	Login string `json:"login"`
}

type ghPull struct {
	Number      int         `json:"number"`
	Title       string      `json:"title"`
	State       string      `json:"state"`
	HeadRefName string      `json:"headRefName"`
	BaseRefName string      `json:"baseRefName"`
	Author      ghPullActor `json:"author"`
	URL         string      `json:"url"`
}

func (p ghPull) pull() Pull {
	return Pull{
		Number: p.Number,
		Title:  p.Title,
		State:  strings.ToLower(p.State), // OPEN, CLOSED or MERGED
		Head:   p.HeadRefName,
		Base:   p.BaseRefName,
		Author: p.Author.Login,
		URL:    p.URL,
	}
}

// ghCheck is a check run (name, status, conclusion) or a commit status (context, state).
type ghCheck struct {
	Type       string `json:"__typename"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Context    string `json:"context"`
	State      string `json:"state"`
}

type ghDetail struct {
	ghPull
	Body    string    `json:"body"`
	HeadOID string    `json:"headRefOid"`
	Checks  []ghCheck `json:"statusCheckRollup"`
	Reviews []struct {
		Author ghPullActor `json:"author"`
		State  string      `json:"state"`
		Body   string      `json:"body"`
	} `json:"reviews"`
	Comments []struct {
		Author    ghPullActor `json:"author"`
		Body      string      `json:"body"`
		CreatedAt time.Time   `json:"createdAt"`
	} `json:"comments"`
}

// listPulls asks for the open pull requests first and fills what is left with the others,
// so that newer closed ones never push an open one out.
func listPulls(ctx context.Context, gh pullGH) ([]Pull, error) {
	pulls := []Pull{}
	// The frame holds {"pull_requests":[...]}.
	size := len(`{"pull_requests":[]}`)
	for _, state := range []string{"open", "closed"} { // closed includes merged
		left := maxPulls - len(pulls)
		if left <= 0 {
			break
		}
		out, err := gh.run(ctx, nil, "pr", "list", "--state", state, "--limit", strconv.Itoa(left), "--json", pullListFields)
		if err != nil {
			return nil, err
		}
		var found []ghPull
		if err := json.Unmarshal(out, &found); err != nil {
			return nil, errPullAnswer
		}
		for _, f := range found[:min(len(found), left)] {
			p := f.pull()
			if size += pullSize(p) + 1; size > maxPullResult {
				return pulls, nil
			}
			pulls = append(pulls, p)
		}
	}
	return pulls, nil
}

// getPull returns the pull request and its head commit.
func getPull(ctx context.Context, gh pullGH, number int) (PullDetail, string, error) {
	out, err := gh.run(ctx, nil, "pr", "view", strconv.Itoa(number), "--json", pullViewFields)
	if err != nil {
		return PullDetail{}, "", err
	}
	var v ghDetail
	if err := json.Unmarshal(out, &v); err != nil || v.HeadOID == "" {
		return PullDetail{}, "", errPullAnswer
	}
	methods, err := mergeMethods(ctx, gh)
	if err != nil {
		return PullDetail{}, "", err
	}
	d := PullDetail{
		Pull:         v.pull(),
		Body:         v.Body,
		Checks:       []Check{},
		Reviews:      []Review{},
		Comments:     []Comment{},
		MergeMethods: methods,
	}
	for _, c := range v.Checks {
		d.Checks = append(d.Checks, mapCheck(c))
	}
	for _, r := range v.Reviews {
		d.Reviews = append(d.Reviews, Review{Author: r.Author.Login, State: r.State, Body: r.Body})
	}
	for _, c := range v.Comments {
		d.Comments = append(d.Comments, Comment{Author: c.Author.Login, Body: c.Body, TS: c.CreatedAt.UnixMilli()})
	}
	fitDetail(&d)
	return d, v.HeadOID, nil
}

// mergeMethods returns the methods the repository allows. gh fills {owner} and {repo} from
// the project's checkout.
func mergeMethods(ctx context.Context, gh pullGH) ([]string, error) {
	out, err := gh.api(ctx, "repos/{owner}/{repo}")
	if err != nil {
		return nil, err
	}
	var repo struct {
		Merge  bool `json:"allow_merge_commit"`
		Squash bool `json:"allow_squash_merge"`
		Rebase bool `json:"allow_rebase_merge"`
	}
	if err := json.Unmarshal(out, &repo); err != nil {
		return nil, errPullAnswer
	}
	methods := []string{}
	if repo.Merge {
		methods = append(methods, "merge")
	}
	if repo.Squash {
		methods = append(methods, "squash")
	}
	if repo.Rebase {
		methods = append(methods, "rebase")
	}
	return methods, nil
}

// mapCheck maps a state of GitHub to a status and a conclusion. A state that is not known
// here is pending, with no conclusion.
func mapCheck(c ghCheck) Check {
	if c.Type == "StatusContext" {
		out := Check{Name: c.Context, Status: "pending"}
		switch c.State {
		case "SUCCESS":
			out.Status, out.Conclusion = "completed", pullConclusion("success")
		case "FAILURE", "ERROR":
			out.Status, out.Conclusion = "completed", pullConclusion("failure")
		}
		return out
	}
	out := Check{Name: c.Name, Status: "pending"}
	switch c.Status {
	case "QUEUED":
		out.Status = "queued"
	case "IN_PROGRESS":
		out.Status = "in_progress"
	case "COMPLETED":
		switch c.Conclusion {
		case "SUCCESS", "FAILURE", "NEUTRAL", "CANCELLED", "SKIPPED", "TIMED_OUT",
			"ACTION_REQUIRED", "STALE", "STARTUP_FAILURE":
			out.Status, out.Conclusion = "completed", pullConclusion(strings.ToLower(c.Conclusion))
		}
	}
	return out
}

func pullConclusion(s string) *string { return &s }

// fitDetail cuts d until {"pull_request":d} fits one frame. Entries go only when the
// answer is too large without any body: the oldest comments, then the oldest reviews, then
// checks, failed ones last. The bodies then share the room that is left, in this order: the
// description, the reviews and the comments, newest first.
func fitDetail(d *PullDetail) {
	body := d.Body
	reviews := make([]string, len(d.Reviews))
	comments := make([]string, len(d.Comments))
	d.Body = ""
	for i := range d.Reviews {
		reviews[i], d.Reviews[i].Body = d.Reviews[i].Body, ""
	}
	for i := range d.Comments {
		comments[i], d.Comments[i].Body = d.Comments[i].Body, ""
	}

	size := len(`{"pull_request":}`) + pullSize(d)
	for size > maxPullResult && len(d.Comments) > 0 {
		size -= pullSize(d.Comments[0]) + 1
		d.Comments, comments = d.Comments[1:], comments[1:]
	}
	for size > maxPullResult && len(d.Reviews) > 0 {
		size -= pullSize(d.Reviews[0]) + 1
		d.Reviews, reviews = d.Reviews[1:], reviews[1:]
	}
	if size > maxPullResult {
		slices.SortStableFunc(d.Checks, func(a, b Check) int { return checkRank(a) - checkRank(b) })
		for size > maxPullResult && len(d.Checks) > 0 {
			size -= pullSize(d.Checks[len(d.Checks)-1]) + 1
			d.Checks = d.Checks[:len(d.Checks)-1]
		}
	}

	room := max(maxPullResult-size, 0)
	d.Body, room = cutPullBody(body, room)
	for i := len(reviews) - 1; i >= 0; i-- {
		d.Reviews[i].Body, room = cutPullBody(reviews[i], room)
	}
	for i := len(comments) - 1; i >= 0; i-- {
		d.Comments[i].Body, room = cutPullBody(comments[i], room)
	}
}

func checkRank(c Check) int {
	if c.Conclusion != nil && *c.Conclusion == "failure" {
		return 0
	}
	return 1
}

// pullSize is the length of v as JSON. The types here always encode.
func pullSize(v any) int {
	b, _ := json.Marshal(v)
	return len(b)
}

// cutPullBody returns s, cut so that it takes at most room bytes inside a JSON string, and
// the room that is left.
func cutPullBody(s string, room int) (string, int) {
	if n := pullSize(s) - 2; n <= room {
		return s, room - n
	}
	mark := pullSize(pullCutMark) - 2
	if room < mark {
		return "", room
	}
	left, end := room-mark, 0
	for i, r := range s {
		n := pullSize(string(r)) - 2
		if n > left {
			end = i
			break
		}
		left -= n
	}
	return s[:end] + pullCutMark, left
}

func reviewPull(ctx context.Context, gh pullGH, number int, event, body string) error {
	if number < 1 {
		return errPullNumber
	}
	var flag string
	switch event {
	case "comment":
		flag = "--comment"
	case "approve":
		flag = "--approve"
	case "request_changes":
		flag = "--request-changes"
	default:
		return errReviewEvent
	}
	args := []string{"pr", "review", strconv.Itoa(number), flag}
	var stdin []byte
	switch {
	case strings.TrimSpace(body) != "":
		args = append(args, "--body-file", "-")
		stdin = []byte(body)
	case event != "approve":
		return errReviewBody
	}
	_, err := gh.run(ctx, stdin, args...)
	return err
}

// mergePull merges the pull request if its head is still head, the commit the member was
// shown.
func mergePull(ctx context.Context, gh pullGH, number int, method, head string) (MergeResult, error) {
	if number < 1 {
		return MergeResult{}, errPullNumber
	}
	if method != "merge" && method != "squash" && method != "rebase" {
		return MergeResult{}, errMergeMethod
	}
	if head == "" {
		return MergeResult{}, errUnseenPull
	}
	n := strconv.Itoa(number)
	if _, err := gh.run(ctx, nil, "pr", "merge", n, "--"+method, "--match-head-commit", head); err != nil {
		if headChanged(ctx, gh, n, head, err) {
			return MergeResult{}, errHeadChanged
		}
		return MergeResult{}, err
	}

	// gh succeeded. A repository with a merge queue has only queued the pull request.
	res := MergeResult{Merged: true}
	out, err := gh.run(ctx, nil, "pr", "view", n, "--json", "state,mergeCommit")
	if err != nil {
		return res, nil // the merge is done; only its commit is not known
	}
	var v struct {
		State       string `json:"state"`
		MergeCommit *struct {
			OID string `json:"oid"`
		} `json:"mergeCommit"`
	}
	if json.Unmarshal(out, &v) != nil {
		return res, nil
	}
	res.Merged = v.State == "MERGED"
	if res.Merged && v.MergeCommit != nil && v.MergeCommit.OID != "" {
		res.SHA = &v.MergeCommit.OID
	}
	return res, nil
}

// headChanged tells whether a merge failed because the pull request has another head than
// head, from GitHub's words or else from reading it again.
func headChanged(ctx context.Context, gh pullGH, number, head string, mergeErr error) bool {
	if strings.Contains(mergeErr.Error(), "Head branch was modified") {
		return true
	}
	out, err := gh.run(ctx, nil, "pr", "view", number, "--json", "headRefOid")
	if err != nil {
		return false
	}
	var v struct {
		HeadOID string `json:"headRefOid"`
	}
	return json.Unmarshal(out, &v) == nil && v.HeadOID != "" && v.HeadOID != head
}
