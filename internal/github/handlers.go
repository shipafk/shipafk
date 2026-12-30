// The github.pr.* and github.runs.* methods. github.repos.list is served by
// internal/project.
//
// The router has already checked the role and the access to the project. What a method that
// changes something needs on top, a project that is not archived and a connected GitHub
// account, is checked here, with the member taken from the caller and never from the params.
package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/rpc"
)

var (
	errArchived = ghError("failed_precondition", "This project is archived.")
	errNoCaller = ghError("permission_denied", "You do not have access to this.")
)

// Register registers the methods on r, each behind the GitHub switch. The project_id and
// session_id resolvers are the ones other modules set.
func (s *Service) Register(r *rpc.Router) {
	// These two put an entry to work in the queue, which runs only with the landing switch on.
	queued := func(h rpc.Handler) rpc.Handler { return s.cfg.Features.Wrap(feature.Landing, h) }
	for name, h := range map[string]rpc.Handler{
		"github.pr.list":           s.handlePullList,
		"github.pr.get":            s.handlePullGet,
		"github.pr.create":         queued(s.handlePullCreate),
		"github.pr.review":         s.handlePullReview,
		"github.pr.files":          s.handlePullFiles,
		"github.pr.threads":        s.handlePullThreads,
		"github.pr.thread.reply":   s.handleThreadReply,
		"github.pr.thread.resolve": s.handleThreadResolve,
		"github.pr.merge":          s.handlePullMerge,
		"github.pr.update_branch":  queued(s.handlePullUpdateBranch),
		"github.runs.list":         s.handleRunList,
		"github.runs.get":          s.handleRunGet,
		"github.runs.rerun":        s.handleRunRerun,
	} {
		r.Register(name, s.cfg.Features.Wrap(feature.GitHub, h))
	}
}

// decode reads the params of req into params and returns the member who asks.
func decode(req *rpc.Request, params any) (memberID string, err error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok || c.MemberID() == "" {
		return "", errNoCaller
	}
	if err := json.Unmarshal(req.Params, params); err != nil {
		return "", err
	}
	return c.MemberID(), nil
}

// writable refuses a change to an archived project, and one by a member who has not connected
// GitHub.
func (s *Service) writable(ctx context.Context, memberID, projectID string) error {
	p, err := s.cfg.Projects(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return errRunNoProj
	}
	if err != nil {
		return err
	}
	if p.Archived {
		return errArchived
	}
	return s.Connected(ctx, memberID)
}

// pullParams are the params of the methods that name one pull request.
type pullParams struct {
	ProjectID string `json:"project_id"`
	Number    int    `json:"number"`
}

// runParams are the params of the methods that name one workflow run.
type runParams struct {
	ProjectID string `json:"project_id"`
	RunID     int64  `json:"run_id"`
}

// empty is the result of the methods that answer with nothing.
type empty struct{}

func (s *Service) handlePullList(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
	}
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	pulls, err := s.ListPulls(ctx, memberID, p.ProjectID)
	if err != nil {
		return nil, err
	}
	return struct {
		PullRequests []Pull `json:"pull_requests"`
	}{pulls}, nil
}

func (s *Service) handlePullGet(ctx context.Context, req *rpc.Request) (any, error) {
	var p pullParams
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	detail, err := s.GetPull(ctx, memberID, p.ProjectID, p.Number)
	if err != nil {
		return nil, err
	}
	return struct {
		PullRequest PullDetail `json:"pull_request"`
	}{detail}, nil
}

func (s *Service) handlePullCreate(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		SessionID string `json:"session_id"`
		Title     string `json:"title"`
		Body      string `json:"body"`
	}
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	v, err := s.cfg.Sessions.Get(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	if err := s.writable(ctx, memberID, v.ProjectID); err != nil {
		return nil, err
	}
	// CreatePull refuses everyone but the session's member.
	l, err := s.CreatePull(ctx, p.SessionID, memberID, p.Title, p.Body)
	if err != nil {
		return nil, err
	}
	return s.landingAnswer(ctx, l.ID)
}

func (s *Service) handlePullReview(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		pullParams
		Event    string        `json:"event"`
		Body     *string       `json:"body"`
		HeadSHA  string        `json:"head_sha"`
		Comments []LineComment `json:"comments"`
	}
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	if err := s.writable(ctx, memberID, p.ProjectID); err != nil {
		return nil, err
	}
	var body string
	if p.Body != nil {
		body = *p.Body
	}
	if len(p.Comments) > 0 {
		gh, err := s.pullGH(ctx, memberID, p.ProjectID)
		if err != nil {
			return nil, err
		}
		if err := reviewLines(ctx, gh, p.Number, p.Event, body, p.HeadSHA, p.Comments); err != nil {
			return nil, err
		}
		return empty{}, nil
	}
	if err := s.ReviewPull(ctx, memberID, p.ProjectID, p.Number, p.Event, body); err != nil {
		return nil, err
	}
	return empty{}, nil
}

func (s *Service) handlePullMerge(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		pullParams
		Method string `json:"method"`
	}
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	if err := s.writable(ctx, memberID, p.ProjectID); err != nil {
		return nil, err
	}
	res, err := s.MergePull(ctx, memberID, p.ProjectID, p.Number, p.Method)
	if err != nil {
		return nil, err
	}
	// The entry of this pull request is not left to wait for the next look.
	s.Look(p.ProjectID)
	return res, nil
}

func (s *Service) handlePullUpdateBranch(ctx context.Context, req *rpc.Request) (any, error) {
	var p pullParams
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	if err := s.writable(ctx, memberID, p.ProjectID); err != nil {
		return nil, err
	}
	l, err := s.UpdateBranch(ctx, memberID, p.ProjectID, p.Number)
	if err != nil {
		return nil, err
	}
	return s.landingAnswer(ctx, l.ID)
}

func (s *Service) handleRunList(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string  `json:"project_id"`
		Branch    *string `json:"branch"`
	}
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	var branch string
	if p.Branch != nil {
		branch = *p.Branch
	}
	runs, err := s.ListRuns(ctx, memberID, p.ProjectID, branch)
	if err != nil {
		return nil, err
	}
	return struct {
		Runs []Run `json:"runs"`
	}{runs}, nil
}

func (s *Service) handleRunGet(ctx context.Context, req *rpc.Request) (any, error) {
	var p runParams
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	run, err := s.GetRun(ctx, memberID, p.ProjectID, p.RunID)
	if err != nil {
		return nil, err
	}
	return struct {
		Run RunDetail `json:"run"`
	}{run}, nil
}

func (s *Service) handleRunRerun(ctx context.Context, req *rpc.Request) (any, error) {
	var p runParams
	memberID, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	if err := s.writable(ctx, memberID, p.ProjectID); err != nil {
		return nil, err
	}
	if err := s.Rerun(ctx, memberID, p.ProjectID, p.RunID); err != nil {
		return nil, err
	}
	return empty{}, nil
}

// wireLanding is a landing as protocol/schema/landing.json has it.
type wireLanding struct {
	ID        string         `json:"id"`
	State     string         `json:"state"`
	Position  *int           `json:"position"`
	ProjectID string         `json:"project_id"`
	SessionID string         `json:"session_id"`
	Mode      string         `json:"mode"`
	PRNumber  *int           `json:"pr_number"`
	Attempts  int            `json:"attempts"`
	Detail    landing.Detail `json:"detail"`
	CreatedAt int64          `json:"created_at"`
	UpdatedAt int64          `json:"updated_at"`
}

// landingResult is the result of the methods that answer with a landing.
type landingResult struct {
	Landing wireLanding `json:"landing"`
}

// landingAnswer reads the landing id as it is stored now.
func (s *Service) landingAnswer(ctx context.Context, id string) (any, error) {
	var w wireLanding
	var detail string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT id, state, position, project_id, session_id, mode, pr_number,
		attempts, detail, created_at, updated_at FROM landings WHERE id = ?`, id).
		Scan(&w.ID, &w.State, &w.Position, &w.ProjectID, &w.SessionID, &w.Mode, &w.PRNumber,
			&w.Attempts, &detail, &w.CreatedAt, &w.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("github: read a landing: %w", err)
	}
	if err := json.Unmarshal([]byte(detail), &w.Detail); err != nil {
		return nil, fmt.Errorf("github: read the detail of a landing: %w", err)
	}
	return landingResult{w}, nil
}
