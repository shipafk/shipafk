// Reviewing a pull request in detail (F-40): its files with their diffs, the threads on
// lines, and a review that carries comments on lines.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	pullFilesPage = 100      // files of one call to GitHub, the most it gives
	maxFileHunks  = 40 << 10 // bytes of the diff of one file
	maxThreads    = 100
	maxReplies    = 50
)

var (
	errPullCursor  = pullError("invalid_argument", "The cursor is not valid; start again without it.")
	errNoThread    = pullError("not_found", "This conversation is not part of this pull request.")
	errLinesOrder  = pullError("invalid_argument", "The lines of a comment are not in order.")
	errReviewStale = pullError("conflict", "Load the files of this pull request again before you comment on lines.")
	errLineGone    = pullError("failed_precondition", "GitHub cannot place a comment: its line is not part of this pull request. Load the files again and move or remove it.")
)

// lineGone is how GitHub refuses a comment on a line that the pull request does not show.
var lineGone = regexp.MustCompile(`(?i)could not be resolved|must be part of the (same )?(diff|hunk)|not part of the pull request`)

// PullFile is a file a pull request changes.
type PullFile struct {
	Path      string        `json:"path"`
	OldPath   *string       `json:"old_path"`
	Status    string        `json:"status"`
	Added     int           `json:"added"`
	Removed   int           `json:"removed"`
	Binary    bool          `json:"binary"`
	Hunks     []gitops.Hunk `json:"hunks"`
	Truncated bool          `json:"truncated"`
}

// PullFiles is one page of the files of a pull request.
type PullFiles struct {
	HeadSHA    string     `json:"head_sha"`
	Files      []PullFile `json:"files"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

// PullThread is a conversation on a line of a pull request.
type PullThread struct {
	ID       string    `json:"id"`
	Path     string    `json:"path"`
	Line     *int      `json:"line"`
	Side     string    `json:"side"`
	Resolved bool      `json:"resolved"`
	Outdated bool      `json:"outdated"`
	Comments []Comment `json:"comments"`
}

// LineComment is a comment on lines that a review carries.
type LineComment struct {
	Path    string `json:"path"`
	Side    string `json:"side"` // new or old
	Line    int    `json:"line"`
	EndLine int    `json:"end_line"`
	Text    string `json:"text"`
}

// pullFiles returns the files from the place that cursor names, as many as fit one frame. The
// cursor is the number of files that were given before.
func pullFiles(ctx context.Context, gh pullGH, number int, cursor string) (PullFiles, error) {
	from := 0
	if cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err != nil || n < 1 {
			return PullFiles{}, errPullCursor
		}
		from = n
	}
	out, err := gh.run(ctx, nil, "pr", "view", strconv.Itoa(number), "--json", "headRefOid")
	if err != nil {
		return PullFiles{}, err
	}
	var head struct {
		OID string `json:"headRefOid"`
	}
	if json.Unmarshal(out, &head) != nil || head.OID == "" {
		return PullFiles{}, errPullAnswer
	}
	out, err = gh.api(ctx, fmt.Sprintf("repos/{owner}/{repo}/pulls/%d/files?per_page=%d&page=%d", number, pullFilesPage, from/pullFilesPage+1))
	if err != nil {
		return PullFiles{}, err
	}
	var found []struct {
		Name     string  `json:"filename"`
		Previous string  `json:"previous_filename"`
		Status   string  `json:"status"`
		Added    int     `json:"additions"`
		Removed  int     `json:"deletions"`
		Patch    *string `json:"patch"`
	}
	if json.Unmarshal(out, &found) != nil {
		return PullFiles{}, errPullAnswer
	}
	page := PullFiles{HeadSHA: head.OID, Files: []PullFile{}, NextCursor: "1000000"}
	size := pullSize(page)
	page.NextCursor = ""
	at := from
	for _, f := range found[min(from%pullFilesPage, len(found)):] {
		file := PullFile{Path: f.Name, Status: "M", Added: f.Added, Removed: f.Removed, Hunks: []gitops.Hunk{}}
		switch f.Status {
		case "added", "copied":
			file.Status = "A"
		case "removed":
			file.Status = "D"
		case "renamed":
			file.Status, file.OldPath = "R", &f.Previous
		}
		if f.Patch != nil {
			file.Hunks, file.Truncated = cutHunks(*f.Patch)
		} else if f.Added+f.Removed > 0 {
			file.Truncated = true // GitHub gives no diff of a large file
		} else {
			file.Binary = f.Status != "renamed"
		}
		if size += pullSize(file) + 1; size > maxPullResult && len(page.Files) > 0 {
			page.NextCursor = strconv.Itoa(at)
			return page, nil
		}
		page.Files = append(page.Files, file)
		at++
	}
	if len(found) == pullFilesPage {
		page.NextCursor = strconv.Itoa(at)
	}
	return page, nil
}

func cutHunks(patch string) (hunks []gitops.Hunk, cut bool) {
	all, _ := gitops.ParsePatch(patch)
	hunks = []gitops.Hunk{}
	size := 0
	for _, h := range all {
		lines := h.Lines
		h.Lines = nil
		size += pullSize(h) + 8
		for i, l := range lines {
			if size += pullSize(l) + 1; size > maxFileHunks {
				h.Lines = lines[:i]
				if i > 0 {
					hunks = append(hunks, h)
				}
				return hunks, true
			}
		}
		h.Lines = lines
		hunks = append(hunks, h)
	}
	return hunks, false
}

const threadsQuery = `query($owner:String!,$repo:String!,$number:Int!){repository(owner:$owner,name:$repo){pullRequest(number:$number){` +
	`reviewThreads(first:100){pageInfo{hasNextPage} nodes{id isResolved isOutdated path line diffSide ` +
	`comments(first:50){pageInfo{hasNextPage} nodes{author{login} body createdAt}}}}}}}`

// graph calls GitHub's GraphQL API for the project's repository. vars are KEY=value pairs
// that are sent as text.
func (gh pullGH) graph(ctx context.Context, into any, query string, vars ...string) error {
	args := []string{"api", "graphql", "-F", "owner={owner}", "-F", "repo={repo}", "-f", "query=" + query}
	out, err := gh.run(ctx, nil, append(args, vars...)...)
	if err != nil {
		return err
	}
	if json.Unmarshal(out, into) != nil {
		return errPullAnswer
	}
	return nil
}

func pullThreads(ctx context.Context, gh pullGH, number int) (threads []PullThread, cut bool, err error) {
	type page struct {
		More bool `json:"hasNextPage"`
	}
	var answer struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					ReviewThreads struct {
						Page  page `json:"pageInfo"`
						Nodes []struct {
							ID       string `json:"id"`
							Resolved bool   `json:"isResolved"`
							Outdated bool   `json:"isOutdated"`
							Path     string `json:"path"`
							Line     *int   `json:"line"`
							Side     string `json:"diffSide"`
							Comments struct {
								Page  page `json:"pageInfo"`
								Nodes []struct {
									Author *ghPullActor `json:"author"`
									Body   string       `json:"body"`
									At     time.Time    `json:"createdAt"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := gh.graph(ctx, &answer, threadsQuery, "-F", "number="+strconv.Itoa(number)); err != nil {
		return nil, false, err
	}
	pr := answer.Data.Repository.PullRequest
	if pr == nil {
		return nil, false, errPullAnswer
	}
	threads, cut = []PullThread{}, pr.ReviewThreads.Page.More
	size := len(`{"threads":[],"truncated":true}`)
	for _, n := range pr.ReviewThreads.Nodes {
		t := PullThread{ID: n.ID, Path: n.Path, Line: n.Line, Side: "new", Resolved: n.Resolved, Outdated: n.Outdated, Comments: []Comment{}}
		if n.Side == "LEFT" {
			t.Side = "old"
		}
		cut = cut || n.Comments.Page.More
		for _, c := range n.Comments.Nodes {
			author := "ghost" // what GitHub shows for an account that is gone
			if c.Author != nil {
				author = c.Author.Login
			}
			body, _ := cutPullBody(c.Body, 8<<10)
			cut = cut || body != c.Body
			t.Comments = append(t.Comments, Comment{Author: author, Body: body, TS: c.At.UnixMilli()})
		}
		if size += pullSize(t) + 1; size > maxPullResult {
			return threads, true, nil
		}
		threads = append(threads, t)
	}
	return threads, cut, nil
}

const threadOwnerQuery = `query($owner:String!,$repo:String!,$id:ID!){repository(owner:$owner,name:$repo){id} ` +
	`node(id:$id){... on PullRequestReviewThread{pullRequest{number repository{id}}}}}`

// ownThread refuses a thread that is not of this pull request: an id names one anywhere on
// GitHub.
func ownThread(ctx context.Context, gh pullGH, number int, id string) error {
	if id == "" || strings.ContainsAny(id, "\x00\n") || len(id) > 200 {
		return errNoThread
	}
	var answer struct {
		Data struct {
			Repository struct {
				ID string `json:"id"`
			} `json:"repository"`
			Node *struct {
				PullRequest *struct {
					Number     int `json:"number"`
					Repository struct {
						ID string `json:"id"`
					} `json:"repository"`
				} `json:"pullRequest"`
			} `json:"node"`
		} `json:"data"`
	}
	if err := gh.graph(ctx, &answer, threadOwnerQuery, "-f", "id="+id); err != nil {
		return err
	}
	node := answer.Data.Node
	if node == nil || node.PullRequest == nil || node.PullRequest.Number != number ||
		answer.Data.Repository.ID == "" || node.PullRequest.Repository.ID != answer.Data.Repository.ID {
		return errNoThread
	}
	return nil
}

func replyThread(ctx context.Context, gh pullGH, number int, id, body string) error {
	if strings.TrimSpace(body) == "" {
		return errReviewBody
	}
	if err := ownThread(ctx, gh, number, id); err != nil {
		return err
	}
	_, err := gh.run(ctx, nil, "api", "graphql", "-f", "query=mutation($id:ID!,$body:String!){"+
		"addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$id,body:$body}){comment{id}}}", "-f", "id="+id, "-f", "body="+body)
	return err
}

func resolveThread(ctx context.Context, gh pullGH, number int, id string, resolved bool) error {
	if err := ownThread(ctx, gh, number, id); err != nil {
		return err
	}
	mutation := "resolveReviewThread"
	if !resolved {
		mutation = "unresolveReviewThread"
	}
	_, err := gh.run(ctx, nil, "api", "graphql", "-f", "query=mutation($id:ID!){"+mutation+"(input:{threadId:$id}){thread{id}}}", "-f", "id="+id)
	return err
}

// reviewLines submits one review with comments on lines. headSHA is the commit whose diff
// the member saw: GitHub places the lines in it.
func reviewLines(ctx context.Context, gh pullGH, number int, event, body, headSHA string, comments []LineComment) error {
	if number < 1 {
		return errPullNumber
	}
	if headSHA == "" {
		return errReviewStale
	}
	type line struct {
		Path      string `json:"path"`
		Body      string `json:"body"`
		Side      string `json:"side"`
		Line      int    `json:"line"`
		StartSide string `json:"start_side,omitempty"`
		StartLine int    `json:"start_line,omitempty"`
	}
	review := struct {
		Commit   string `json:"commit_id"`
		Body     string `json:"body,omitempty"`
		Event    string `json:"event"`
		Comments []line `json:"comments"`
	}{Commit: headSHA, Body: body}
	switch event {
	case "comment":
		review.Event = "COMMENT"
	case "approve":
		review.Event = "APPROVE"
	case "request_changes":
		review.Event = "REQUEST_CHANGES"
	default:
		return errReviewEvent
	}
	for _, c := range comments {
		if strings.TrimSpace(c.Text) == "" {
			return errReviewBody
		}
		if c.Line < 1 || c.EndLine < c.Line {
			return errLinesOrder
		}
		l := line{Path: c.Path, Body: c.Text, Side: "RIGHT", Line: c.EndLine}
		if c.Side == "old" {
			l.Side = "LEFT"
		}
		if c.EndLine > c.Line {
			l.StartLine, l.StartSide = c.Line, l.Side
		}
		review.Comments = append(review.Comments, l)
	}
	in, err := json.Marshal(review)
	if err != nil {
		return errPullAnswer
	}
	_, err = gh.run(ctx, in, "api", "--method", "POST", fmt.Sprintf("repos/{owner}/{repo}/pulls/%d/reviews", number), "--input", "-")
	if told, ok := errors.AsType[*rpc.Error](err); ok && lineGone.MatchString(told.Message) {
		return errLineGone
	}
	return err
}

func (s *Service) handlePullFiles(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		pullParams
		Cursor string `json:"cursor"`
	}
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	if p.Number < 1 {
		return nil, errPullNumber
	}
	gh, err := s.pullGH(ctx, memberID, p.ProjectID)
	if err != nil {
		return nil, err
	}
	return pullFiles(ctx, gh, p.Number, p.Cursor)
}

func (s *Service) handlePullThreads(ctx context.Context, req *rpc.Request) (any, error) {
	var p pullParams
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	if p.Number < 1 {
		return nil, errPullNumber
	}
	gh, err := s.pullGH(ctx, memberID, p.ProjectID)
	if err != nil {
		return nil, err
	}
	threads, cut, err := pullThreads(ctx, gh, p.Number)
	if err != nil {
		return nil, err
	}
	return struct {
		Threads   []PullThread `json:"threads"`
		Truncated bool         `json:"truncated,omitempty"`
	}{threads, cut}, nil
}

type threadParams struct {
	pullParams
	ThreadID string `json:"thread_id"`
	Body     string `json:"body"`
	Resolved bool   `json:"resolved"`
}

func (s *Service) changeThread(ctx context.Context, req *rpc.Request, change func(context.Context, pullGH, threadParams) error) (any, error) {
	var p threadParams
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	if err := s.writable(ctx, memberID, p.ProjectID); err != nil {
		return nil, err
	}
	gh, err := s.pullGH(ctx, memberID, p.ProjectID)
	if err != nil {
		return nil, err
	}
	if err := change(ctx, gh, p); err != nil {
		return nil, err
	}
	return empty{}, nil
}

func (s *Service) handleThreadReply(ctx context.Context, req *rpc.Request) (any, error) {
	return s.changeThread(ctx, req, func(ctx context.Context, gh pullGH, p threadParams) error {
		return replyThread(ctx, gh, p.Number, p.ThreadID, p.Body)
	})
}

func (s *Service) handleThreadResolve(ctx context.Context, req *rpc.Request) (any, error) {
	return s.changeThread(ctx, req, func(ctx context.Context, gh pullGH, p threadParams) error {
		return resolveThread(ctx, gh, p.Number, p.ThreadID, p.Resolved)
	})
}
