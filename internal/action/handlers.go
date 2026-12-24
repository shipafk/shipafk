// The action.* methods. The router has already checked the role and the access to the
// project. The proof of a protected action is the handler's, through CheckProtected. No
// handler logs its params.
package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	kindService = "service"
	// channelLog is the channel kind of a run's log.
	channelLog = "log"
)

var (
	errNoCaller  = &rpc.Error{Code: -32000, DataCode: "permission_denied", Message: "You do not have access to this."}
	errNoConfirm = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "Check what will run and confirm it, then run it again."}
)

// Register registers the action.* methods on r, each behind the actions switch, and the
// run_id scope resolver. The project_id and session_id resolvers are the ones the terminal
// module sets.
func (s *Service) Register(r *rpc.Router) {
	r.SetResolver("run_id", s.target)
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.cfg.Features.Wrap(feature.Actions, h))
	}
	handle("action.list", s.handleList)
	handle("action.run", s.handleRun)
	handle("action.cancel", s.handleCancel)
	handle("action.runs", s.handleRuns)
}

// Confirmation is the params member confirm: what the person was shown and agreed to.
type Confirmation struct {
	Command     string  `json:"command"`
	Environment *string `json:"environment"`
	Branch      *string `json:"branch"`
	CommitSHA   *string `json:"commit_sha"`
}

// RunRequest is what a request asks to have started.
type RunRequest struct {
	ProjectID, ActionID, Root string
	Kind                      string            // task or service: the kind the method starts
	Params                    map[string]string // of an integration action
	Confirm                   *Confirmation     // nil when none was sent
}

// Check is everything a run or a start of a service passes before it begins, in this order:
// the action is resolved, the role and for a protected action the proof are checked, then
// the clean main checkout and then the confirmation. It returns the action to start. Every
// refusal of a protected action is written to the audit log. It uses up the proof, so it is
// called once for a request.
func (s *Service) Check(ctx context.Context, req *rpc.Request, run RunRequest) (Resolved, error) {
	by, ok := req.Principal.(rpc.Caller)
	if !ok {
		return Resolved{}, errNoCaller
	}
	ctx = WithMember(ctx, by.MemberID())
	found, err := s.Resolve(ctx, run.ProjectID, run.ActionID)
	if err != nil {
		return Resolved{}, err
	}
	if found.Kind != run.Kind {
		return Resolved{}, &rpc.Error{Code: -32000, DataCode: "invalid_argument",
			Message: fmt.Sprintf("This action is not a %s.", run.Kind)}
	}
	r, err := WithParams(found, run.Params)
	if err != nil {
		return Resolved{}, err
	}
	if err := s.permit(ctx, req, r, run); err != nil {
		if r.Protected {
			s.recordRefusal(ctx, req, r, run.ProjectID, err)
		}
		return Resolved{}, err
	}
	return r, nil
}

// permit is the part of Check that decides about a resolved action.
func (s *Service) permit(ctx context.Context, req *rpc.Request, r Resolved, run RunRequest) error {
	if err := s.CheckProtected(ctx, req, r); err != nil {
		return err
	}
	if r.RequireCleanMain {
		if err := s.CheckCleanMain(ctx, run.ProjectID, run.Root); err != nil {
			return err
		}
	}
	c := run.Confirm
	if c == nil {
		if r.Protected {
			return errNoConfirm
		}
		return nil
	}
	shown := Description{
		Command: c.Command, Environment: deref(c.Environment), Branch: deref(c.Branch), Commit: deref(c.CommitSHA),
	}
	if err := s.CheckUnchanged(ctx, run.ProjectID, run.ActionID, run.Root, shown); err != nil {
		return err
	}
	// r was resolved before the file was read again just now: it must be what was shown too.
	if r.Command != shown.Command || r.Environment != shown.Environment {
		return failed("The action changed after you confirmed, so check it and confirm again.")
	}
	return nil
}

// Record writes the action.run audit entry of a request about the protected action r that
// did not go through Start, which writes its own: a service that is started, or a request
// that is refused. detail adds names to the entry and never a value.
func (s *Service) Record(ctx context.Context, req *rpc.Request, r Resolved, projectID string, detail map[string]string) error {
	by, ok := req.Principal.(rpc.Caller)
	if !ok {
		return errNoCaller
	}
	all := map[string]string{"action": r.ID, "environment": r.Environment, "project_id": projectID, "method": req.Method}
	for k, v := range detail {
		all[k] = v
	}
	// The entry is written also when the request is given up.
	return s.cfg.Audit.Record(context.WithoutCancel(ctx), audit.Entry{
		MemberID: by.MemberID(), DeviceID: by.DeviceID(), Action: "action.run", Target: r.ID, Detail: all,
	})
}

// recordRefusal keeps a refused protected action in the audit log. The request is refused
// whether or not the entry can be written.
func (s *Service) recordRefusal(ctx context.Context, req *rpc.Request, r Resolved, projectID string, cause error) {
	code := "internal"
	var e *rpc.Error
	if errors.As(cause, &e) {
		code = e.DataCode
	}
	if err := s.Record(ctx, req, r, projectID, map[string]string{"refused": code}); err != nil {
		s.log.Warn("a refused action was not written to the audit log", "error_type", fmt.Sprintf("%T", err))
	}
}

type listedParam struct {
	Key   string `json:"key"`
	Flag  string `json:"flag"`
	Label string `json:"label"`
}

type listedAction struct {
	ID               string        `json:"id"`
	Label            string        `json:"label"`
	Kind             string        `json:"kind"`
	Environment      *string       `json:"environment"`
	Protected        bool          `json:"protected"`
	Command          string        `json:"command"`
	MinRole          *string       `json:"min_role"`
	RequireCleanMain bool          `json:"require_clean_main"`
	Port             *int          `json:"port"`
	Params           []listedParam `json:"params,omitempty"`
}

type listResult struct {
	Branch  *string        `json:"branch"`
	Commit  *string        `json:"commit_sha"`
	Actions []listedAction `json:"actions"`
}

func (s *Service) handleList(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
		Root      string `json:"root"`
	}
	by, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	ctx = WithMember(ctx, by.MemberID())
	all, err := s.Catalogue(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	out := listResult{Actions: []listedAction{}}
	for _, r := range all {
		a := listedAction{
			ID: r.ID, Label: r.Label, Kind: r.Kind, Environment: optional(r.Environment), Protected: r.Protected,
			Command: r.Command, RequireCleanMain: r.RequireCleanMain,
		}
		if r.MinRole != 0 {
			a.MinRole = optional(r.MinRole.String())
		}
		if r.Port > 0 {
			a.Port = &r.Port
		}
		for _, param := range r.Params {
			a.Params = append(a.Params, listedParam{Key: param.Key, Flag: param.Flag, Label: param.Label})
		}
		out.Actions = append(out.Actions, a)
	}
	// The branch and the commit belong to a root: without one they are not in the answer.
	if p.Root == "" {
		return map[string]any{"actions": out.Actions}, nil
	}
	branch, commit, err := s.head(ctx, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	out.Branch, out.Commit = optional(branch), optional(commit)
	return out, nil
}

// head is the branch and the commit a run in root would start from, as Describe gives them.
func (s *Service) head(ctx context.Context, projectID, root string) (branch, commit string, err error) {
	r, err := s.cfg.Git.Resolve(ctx, projectID, root)
	if err != nil {
		return "", "", err
	}
	runner, err := s.cfg.Git.Runner(ctx, memberOf(ctx))
	if err != nil {
		return "", "", err
	}
	if branch, err = headBranch(ctx, runner, r.Dir); err != nil {
		return "", "", err
	}
	commit, err = runner.RevParse(ctx, r.Dir, "-q", "--verify", "HEAD")
	var gitErr *git.Error
	if errors.As(err, &gitErr) && gitErr.ExitCode == 1 {
		return branch, "", nil
	}
	if err != nil {
		return "", "", err
	}
	return branch, commit, nil
}

func (s *Service) handleRun(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string            `json:"project_id"`
		ActionID  string            `json:"action_id"`
		Root      string            `json:"root"`
		Confirm   *Confirmation     `json:"confirm"`
		Params    map[string]string `json:"params"`
	}
	by, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	r, err := s.Check(ctx, req, RunRequest{
		ProjectID: p.ProjectID, ActionID: p.ActionID, Root: p.Root, Kind: kindTask, Params: p.Params, Confirm: p.Confirm,
	})
	if err != nil {
		return nil, err
	}
	run, err := s.Start(WithMember(ctx, by.MemberID()), by, r, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	s.grantLog(ctx, run.ID)
	return map[string]string{"run_id": run.ID, "terminal_id": run.TerminalID}, nil
}

// grantLog lets this connection open the log of a run once. The answer stands without it.
func (s *Service) grantLog(ctx context.Context, runID string) {
	if s.cfg.Grant == nil {
		return
	}
	if err := s.cfg.Grant(ctx, channelLog, runID); err != nil {
		s.log.Warn("the log of a run was not announced", "run_id", runID, "error_type", fmt.Sprintf("%T", err))
	}
}

func (s *Service) handleCancel(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		RunID string `json:"run_id"`
	}
	by, err := decode(req, &p)
	if err != nil {
		return nil, err
	}
	if err := s.Cancel(ctx, by, p.RunID); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

type listedRun struct {
	ID          string  `json:"id"`
	ProjectID   string  `json:"project_id"`
	ActionID    string  `json:"action_id"`
	MemberID    string  `json:"member_id"`
	Environment *string `json:"environment"`
	Root        string  `json:"root"`
	Commit      *string `json:"commit_sha"`
	State       string  `json:"state"`
	ExitCode    *int    `json:"exit_code"`
	TerminalID  *string `json:"terminal_id"`
	StartedAt   int64   `json:"started_at"`
	FinishedAt  *int64  `json:"finished_at"`
}

func (s *Service) handleRuns(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string  `json:"project_id"`
		ActionID  *string `json:"action_id"`
	}
	if _, err := decode(req, &p); err != nil {
		return nil, err
	}
	runs, err := s.Runs(ctx, p.ProjectID, deref(p.ActionID))
	if err != nil {
		return nil, err
	}
	out := []listedRun{}
	for _, r := range runs {
		v := listedRun{
			ID: r.ID, ProjectID: r.ProjectID, ActionID: r.ActionID, MemberID: r.MemberID,
			Environment: optional(r.Environment), Root: r.Root, Commit: optional(r.Commit), State: r.State,
			ExitCode: r.ExitCode, TerminalID: optional(r.TerminalID), StartedAt: r.StartedAt.UnixMilli(),
		}
		if r.FinishedAt != nil {
			at := r.FinishedAt.UnixMilli()
			v.FinishedAt = &at
		}
		s.grantLog(ctx, r.ID)
		out = append(out, v)
	}
	return map[string]any{"runs": out}, nil
}

// decode reads the params of req into p and returns the caller.
func decode(req *rpc.Request, p any) (rpc.Caller, error) {
	by, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errNoCaller
	}
	// The router has validated the params. The error of Unmarshal may quote them.
	if json.Unmarshal(req.Params, p) != nil {
		return nil, errors.New("action: the params cannot be read")
	}
	return by, nil
}

// optional is nil for the empty string, which the protocol writes as null.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
