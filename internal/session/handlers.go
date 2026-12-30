// The session.* methods: who may call each one, and what they answer. The router has already
// checked the role and the access to the project; the rules about a session's own member are
// here, behind the sessions switch. Also what the overlap watcher needs of the sessions.
package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/worktree"
)

const (
	frameMax = 65514 // one control-frame payload (SPEC 6.1)
	envelope = 64    // {"jsonrpc":"2.0","id":<int64>,"result":...} around a result
)

// cursorID is the form of the session id in a cursor of session.list.
var cursorID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

var (
	errCursor       = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The cursor is not valid; start again without it."}
	errRefused      = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "You cannot do this to this session."}
	errNotOver      = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "Only the worktree of an ended or failed session can be removed."}
	errNoTree       = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This session has no worktree."}
	errNoAttachment = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This attachment does not exist."}
	errParams       = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The parameters are not valid for this method."}
)

// BaseCheck says whether base can be where the worktree of a new session starts, in the
// main checkout dir: nil, or why not.
type BaseCheck func(ctx context.Context, dir, base string) error

// Register registers the session methods on r, each behind the sessions switch. The
// project_id and session_id scope resolvers are the ones the project and terminal modules
// set. checkBase is asked about a named base branch before a session starts; nil asks
// nothing.
func (s *Service) Register(r *rpc.Router, checkBase BaseCheck) {
	handle := func(name string, h rpc.Handler, guards ...rpc.Guard) {
		r.Register(name, s.cfg.Features.Wrap(feature.Sessions, h), guards...)
	}
	handle("session.start", s.handleStart(checkBase))
	handle("session.list", s.handleList, rpc.ListFilter)
	handle("session.get", s.handleGet)
	handle("session.prompt", s.handlePrompt)
	handle("agent.commands", s.handleCommands)
	handle("session.configure", s.handleConfigure)
	handle("session.rewind", s.handleRewind)
	handle("session.fork", s.handleFork)
	handle("session.review", s.handleReview)
	handle("session.interrupt", s.handleInterrupt)
	handle("session.end", s.handleEnd)
	handle("session.resume", s.handleResume)
	handle("session.rename", s.handleRename)
	handle("session.worktree.remove", s.handleWorktreeRemove)
}

// sessionView is the schema's session object. The server path of its folder is never sent.
type sessionView struct {
	ID              string  `json:"id"`
	ProjectID       string  `json:"project_id"`
	Project         string  `json:"project"`
	MemberID        string  `json:"member_id"`
	Member          string  `json:"member"`
	Agent           string  `json:"agent"`
	Name            string  `json:"name"`
	State           State   `json:"state"`
	Isolated        bool    `json:"isolated"`
	Branch          *string `json:"branch"`
	BaseBranch      *string `json:"base_branch"`
	BaseCommit      *string `json:"base_commit"`
	PermissionMode  *string `json:"permission_mode"`
	Model           *string `json:"model"`
	TerminalID      *string `json:"terminal_id"`
	PendingApproval *string `json:"pending_approval"`
	LastSeq         int64   `json:"last_seq"`
	CreatedAt       int64   `json:"created_at"`
	UpdatedAt       int64   `json:"updated_at"`
	EndedAt         *int64  `json:"ended_at"`
	EndReason       *string `json:"end_reason"`
	LastActivity    *string `json:"last_activity"`
	Effort          *string `json:"effort"`
	ForkedFrom      *string `json:"forked_from"`
	ChangePending   bool    `json:"change_pending"`
}

// viewColumns is what a session object holds beyond the session's row, read in the same query
// as the row: the project's slug, the member's name, the oldest pending approval and the last
// line of activity. That line is the newest message or tool name of the events, which were
// masked before they were stored, cut to 200 characters. That the agent waits is no activity:
// the state says it, and the last answer says more.
const viewColumns = `
	(SELECT p.slug FROM projects p WHERE p.id = sessions.project_id),
	(SELECT m.display_name FROM members m WHERE m.id = sessions.member_id),
	(SELECT a.id FROM approvals a WHERE a.session_id = sessions.id AND a.state = 'pending' ORDER BY a.created_at, a.id LIMIT 1),
	(SELECT substr(COALESCE(json_extract(e.payload, '$.tool'), json_extract(e.payload, '$.message'), json_extract(e.payload, '$.text')), 1, 200)
		FROM session_events e WHERE e.session_id = sessions.id
			AND e.kind IN ('user_prompt', 'assistant_message', 'tool_started', 'approval_requested', 'needs_input')
			AND COALESCE(json_extract(e.payload, '$.reason'), '') <> 'idle_prompt'
			AND COALESCE(json_extract(e.payload, '$.tool'), json_extract(e.payload, '$.message'), json_extract(e.payload, '$.text')) <> ''
		ORDER BY e.seq DESC LIMIT 1)`

// viewExtras receives viewColumns.
type viewExtras struct {
	project, member       string
	approval, lastMessage *string
}

func (x *viewExtras) dest() []any { return []any{&x.project, &x.member, &x.approval, &x.lastMessage} }

// extendedRow lets scanSession read a row that has more columns after those of the session.
type extendedRow struct {
	row  interface{ Scan(...any) error }
	more []any
}

func (r extendedRow) Scan(dest ...any) error { return r.row.Scan(append(dest, r.more...)...) }

// landingView is the schema's landing object.
type landingView struct {
	ID        string          `json:"id"`
	State     string          `json:"state"`
	Position  *int64          `json:"position"`
	ProjectID string          `json:"project_id"`
	SessionID string          `json:"session_id"`
	Mode      string          `json:"mode"`
	PRNumber  *int64          `json:"pr_number"`
	Attempts  int64           `json:"attempts"`
	Detail    json.RawMessage `json:"detail"`
	CreatedAt int64           `json:"created_at"`
	UpdatedAt int64           `json:"updated_at"`
}

type stateResult struct {
	State State `json:"state"`
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// view is the session object of v, as v is: only what is beyond its row is read.
func (s *Service) view(ctx context.Context, v Session) (sessionView, error) {
	var x viewExtras
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT `+viewColumns+` FROM sessions WHERE id = ?`, v.ID).Scan(x.dest()...)
	if err != nil {
		return sessionView{}, fmt.Errorf("session: read the details of a session: %w", err)
	}
	return viewOf(v, x), nil
}

// views returns the session objects of a project ("" is every project) in one of states (none
// is every state), the last changed first, with one query. A row that only carries a
// configuration landing is not a session to list.
func (s *Service) views(ctx context.Context, projectID string, states []State) ([]sessionView, []Session, error) {
	query := `SELECT ` + sessionColumns + `, ` + viewColumns + ` FROM sessions
		WHERE (? = '' OR project_id = ?) AND COALESCE(end_reason, '') <> ?`
	args := []any{projectID, projectID, EndReasonConfiguration}
	if len(states) > 0 {
		query += ` AND state IN (?` + strings.Repeat(`, ?`, len(states)-1) + `)`
		for _, st := range states {
			args = append(args, string(st))
		}
	}
	rows, err := s.cfg.DB.QueryContext(ctx, query+` ORDER BY updated_at DESC, id`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("session: list sessions: %w", err)
	}
	defer rows.Close()
	var views []sessionView
	var sessions []Session
	for rows.Next() {
		var x viewExtras
		v, err := scanSession(extendedRow{rows, x.dest()})
		if err != nil {
			return nil, nil, err
		}
		views, sessions = append(views, viewOf(v, x)), append(sessions, v)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("session: list sessions: %w", err)
	}
	return views, sessions, nil
}

func viewOf(v Session, x viewExtras) sessionView {
	out := sessionView{
		Project: x.project, Member: x.member, PendingApproval: x.approval, LastActivity: x.lastMessage,
		ID: v.ID, ProjectID: v.ProjectID, MemberID: v.MemberID, Agent: v.Agent, Name: v.Name, State: v.State,
		Isolated: v.Isolated, Branch: optional(v.Branch), BaseBranch: optional(v.BaseBranch),
		BaseCommit: optional(v.BaseCommit), PermissionMode: optional(v.PermissionMode), Model: optional(v.Model),
		TerminalID: optional(v.TerminalID), LastSeq: v.LastSeq, CreatedAt: v.CreatedAt.UnixMilli(),
		UpdatedAt: v.UpdatedAt.UnixMilli(), EndReason: optional(v.EndReason),
		Effort: optional(v.Effort), ForkedFrom: optional(v.ForkedFrom), ChangePending: v.NextSettings != "",
	}
	if !v.EndedAt.IsZero() {
		at := v.EndedAt.UnixMilli()
		out.EndedAt = &at
	}
	return out
}

// landing returns the newest landing of a session, or nil when it has none.
func (s *Service) landing(ctx context.Context, sessionID string) (*landingView, error) {
	var l landingView
	var detail string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT id, state, position, project_id, session_id, mode, pr_number, attempts,
			detail, created_at, updated_at
		FROM landings WHERE session_id = ? ORDER BY created_at DESC, id DESC LIMIT 1`, sessionID).
		Scan(&l.ID, &l.State, &l.Position, &l.ProjectID, &l.SessionID, &l.Mode, &l.PRNumber, &l.Attempts,
			&detail, &l.CreatedAt, &l.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("session: read the landing: %w", err)
	}
	l.Detail = json.RawMessage(detail)
	return &l, nil
}

func requestCaller(req *rpc.Request) (rpc.Caller, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errRefused
	}
	return c, nil
}

// permit says whether a caller may act on a session.
type permit func(c rpc.Caller, v Session) bool

func itsMember(c rpc.Caller, v Session) bool { return c.MemberID() == v.MemberID }

func itsMemberOrAdmin(c rpc.Caller, v Session) bool {
	return itsMember(c, v) || c.Role() >= rpc.RoleAdmin
}

// target returns the session named by the request, when may allows the caller to act on it.
func (s *Service) target(ctx context.Context, req *rpc.Request, may permit) (Session, rpc.Caller, error) {
	c, err := requestCaller(req)
	if err != nil {
		return Session{}, nil, err
	}
	var p struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return Session{}, nil, errParams
	}
	v, err := s.Get(ctx, p.SessionID)
	if err != nil {
		return Session{}, nil, err
	}
	if may != nil && !may(c, v) {
		return Session{}, nil, errRefused
	}
	return v, c, nil
}

// callerDevice is the name of the device a caller uses.
func (s *Service) callerDevice(ctx context.Context, c rpc.Caller) (string, error) {
	if rpc.IsLocal(c) {
		return rpc.LocalDevice, nil
	}
	return s.deviceName(ctx, c.DeviceID())
}

// deviceName is the name of a device, which a prompt is shown with; "" when unknown.
func (s *Service) deviceName(ctx context.Context, deviceID string) (string, error) {
	var name string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT name FROM devices WHERE id = ?`, deviceID).Scan(&name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("session: read the device: %w", err)
	}
	return name, nil
}

func (s *Service) handleStart(checkBase BaseCheck) rpc.Handler {
	return func(ctx context.Context, req *rpc.Request) (any, error) {
		c, err := requestCaller(req)
		if err != nil {
			return nil, err
		}
		var p struct {
			ProjectID      string  `json:"project_id"`
			Name           string  `json:"name"`
			Isolated       bool    `json:"isolated"`
			BaseBranch     *string `json:"base_branch"`
			PermissionMode *string `json:"permission_mode"`
			Model          *string `json:"model"`
			Effort         *string `json:"effort"`
			Prompt         *string `json:"prompt"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, errParams
		}
		value := func(v *string) string {
			if v == nil {
				return ""
			}
			return *v
		}
		start := StartRequest{
			ProjectID: p.ProjectID, MemberID: c.MemberID(), Name: p.Name, Isolated: p.Isolated,
			BaseBranch: value(p.BaseBranch), PermissionMode: value(p.PermissionMode), Model: value(p.Model), Effort: value(p.Effort),
			Prompt: value(p.Prompt),
		}
		// A session in the main checkout works on what is checked out, so it has no base.
		if checkBase != nil && start.Isolated && start.BaseBranch != "" {
			project, err := s.loadProject(ctx, start.ProjectID)
			if err != nil {
				return nil, err
			}
			if err := checkBase(ctx, project.Dir, start.BaseBranch); err != nil {
				return nil, err
			}
		}
		if start.ByDevice, err = s.callerDevice(ctx, c); err != nil {
			return nil, err
		}
		v, err := s.Start(ctx, start)
		if err != nil {
			return nil, err
		}
		out, err := s.view(ctx, v)
		if err != nil {
			return nil, err
		}
		return struct {
			Session sessionView `json:"session"`
		}{out}, nil
	}
}

// listResult is one page of session.list.
type listResult struct {
	Sessions   []sessionView `json:"sessions"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

// listPosition is where a page of session.list ended: the last session handled on it. It is
// a place in the order, not a count, because the order changes while someone pages.
type listPosition struct {
	updatedAt int64
	id        string
}

func positionOf(v Session) listPosition { return listPosition{v.UpdatedAt.UnixMilli(), v.ID} }

func (p listPosition) cursor() string { return strconv.FormatInt(p.updatedAt, 10) + "." + p.id }

// before says whether v comes after p in the order of the list: changed earlier, or at the
// same time with a larger id.
func (p listPosition) before(v Session) bool {
	at := v.UpdatedAt.UnixMilli()
	return at < p.updatedAt || at == p.updatedAt && v.ID > p.id
}

func parseCursor(cursor string) (listPosition, error) {
	at, id, _ := strings.Cut(cursor, ".")
	ms, err := strconv.ParseUint(at, 10, 63)
	if err != nil || !cursorID.MatchString(id) {
		return listPosition{}, errCursor
	}
	return listPosition{int64(ms), id}, nil
}

// handleList answers the sessions of the projects the caller can see, the last changed
// first, as many as fit one frame.
func (s *Service) handleList(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID *string `json:"project_id"`
		States    []State `json:"states"`
		Cursor    *string `json:"cursor"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	var from *listPosition
	if p.Cursor != nil {
		at, err := parseCursor(*p.Cursor)
		if err != nil {
			return nil, err
		}
		from = &at
	}
	projectID := ""
	if p.ProjectID != nil {
		projectID = *p.ProjectID
	}
	views, rows, err := s.views(ctx, projectID, p.States)
	if err != nil {
		return nil, err
	}
	// What is left for the sessions once the longest next_cursor has its room.
	longest := listPosition{1<<63 - 1, "00000000-0000-4000-8000-000000000000"}
	frame, err := json.Marshal(listResult{Sessions: []sessionView{}, NextCursor: longest.cursor()})
	if err != nil {
		return nil, fmt.Errorf("session: encode the list: %w", err)
	}
	room := frameMax - envelope - len(frame)

	result := listResult{Sessions: []sessionView{}}
	var last listPosition
	for i, v := range rows {
		// The cursor grants nothing: access is checked on every page.
		if rpc.ProjectAccess(req.Principal, v.ProjectID) != nil {
			continue
		}
		if from != nil && !from.before(v) {
			continue
		}
		out := views[i]
		b, err := json.Marshal(out)
		if err != nil {
			return nil, fmt.Errorf("session: encode a session: %w", err)
		}
		size := len(b) + 1 // and its comma
		if size > room {
			if len(result.Sessions) > 0 {
				result.NextCursor = last.cursor()
				break
			}
			// It does not fit an empty page either, so paging would never get past it.
			s.log.Warn("a session is too big to be listed", "session_id", v.ID, "bytes", len(b))
			last = positionOf(v)
			continue
		}
		room -= size
		result.Sessions = append(result.Sessions, out)
		last = positionOf(v)
	}
	return result, nil
}

// overlapView is one item of the overlaps of session.get.
type overlapView struct {
	SessionID string   `json:"session_id"`
	Files     []string `json:"files"`
	Truncated bool     `json:"truncated,omitempty"`
}

type getResult struct {
	Session sessionView   `json:"session"`
	Landing *landingView  `json:"landing"`
	Overlap []overlapView `json:"overlap"`
}

// fitOverlaps puts the overlaps into r with as many of their files as fit one frame. Every
// overlapping session stays. The files are added one per overlap in turn, so that one long
// list cannot push out the others.
func fitOverlaps(r *getResult, overlaps []worktree.Overlap) error {
	r.Overlap = make([]overlapView, len(overlaps))
	for i, o := range overlaps {
		r.Overlap[i] = overlapView{SessionID: o.SessionID, Files: []string{}, Truncated: true}
	}
	b, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("session: encode a session: %w", err)
	}
	used := len(b) + envelope
	full := make([]bool, len(overlaps)) // its next file did not fit
	for added := true; added; {
		added = false
		for i, o := range overlaps {
			n := len(r.Overlap[i].Files)
			if full[i] || n == len(o.Files) {
				continue
			}
			file, err := json.Marshal(o.Files[n])
			if err != nil {
				return fmt.Errorf("session: encode a file name: %w", err)
			}
			size := len(file)
			if n > 0 {
				size++ // its comma
			}
			if used+size > frameMax {
				full[i] = true
				continue
			}
			used += size
			r.Overlap[i].Files = append(r.Overlap[i].Files, o.Files[n])
			added = true
		}
	}
	for i, o := range overlaps {
		r.Overlap[i].Truncated = len(r.Overlap[i].Files) < len(o.Files)
	}
	return nil
}

func (s *Service) handleGet(ctx context.Context, req *rpc.Request) (any, error) {
	v, _, err := s.target(ctx, req, nil)
	if err != nil {
		return nil, err
	}
	out, err := s.view(ctx, v)
	if err != nil {
		return nil, err
	}
	landing, err := s.landing(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	result := getResult{Session: out, Landing: landing}
	if err := fitOverlaps(&result, s.cfg.Worktrees.Overlaps(v.ID)); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Service) handlePrompt(ctx context.Context, req *rpc.Request) (any, error) {
	v, c, err := s.target(ctx, req, itsMember)
	if err != nil {
		return nil, err
	}
	var p struct {
		Text        string   `json:"text"`
		Attachments []string `json:"attachments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	device, err := s.callerDevice(ctx, c)
	if err != nil {
		return nil, err
	}
	if err := s.notLanding(ctx, v.ID); err != nil {
		return nil, err
	}
	seq, err := s.promptWith(ctx, v.ID, promptSpec{text: p.Text, byDevice: device, attachments: p.Attachments})
	if err != nil {
		return nil, err
	}
	return struct {
		Seq int64 `json:"seq"`
	}{seq}, nil
}

func (s *Service) handleInterrupt(ctx context.Context, req *rpc.Request) (any, error) {
	v, _, err := s.target(ctx, req, itsMemberOrAdmin)
	if err != nil {
		return nil, err
	}
	state, err := s.Interrupt(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	return stateResult{state}, nil
}

func (s *Service) handleEnd(ctx context.Context, req *rpc.Request) (any, error) {
	v, _, err := s.target(ctx, req, itsMemberOrAdmin)
	if err != nil {
		return nil, err
	}
	state, err := s.End(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	return stateResult{state}, nil
}

func (s *Service) handleResume(ctx context.Context, req *rpc.Request) (any, error) {
	v, _, err := s.target(ctx, req, itsMember)
	if err != nil {
		return nil, err
	}
	state, err := s.Resume(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	return stateResult{state}, nil
}

func (s *Service) handleRename(ctx context.Context, req *rpc.Request) (any, error) {
	v, _, err := s.target(ctx, req, itsMember)
	if err != nil {
		return nil, err
	}
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	// Held as for a change of state, so that session.updated never carries an old state.
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	v, err = s.setRowName(ctx, v.ID, p.Name)
	if err != nil {
		return nil, err
	}
	s.notifyUpdated(ctx, v)
	return stateResult{v.State}, nil
}

// notifyUpdated sends session.updated for a change that is not one of state. The caller
// holds moveMu.
func (s *Service) notifyUpdated(ctx context.Context, v Session) {
	s.cfg.Notifier.Notify(context.WithoutCancel(ctx), "session.updated",
		map[string]any{"session_id": v.ID, "state": string(v.State), "updated_at": v.UpdatedAt.UnixMilli()},
		rpc.Audience{Kind: rpc.AudienceProject, ProjectID: v.ProjectID})
}

// handleWorktreeRemove removes the worktree and the branch of a session that is over.
// Without confirm, the worktree service refuses work that has not landed.
func (s *Service) handleWorktreeRemove(ctx context.Context, req *rpc.Request) (any, error) {
	v, _, err := s.target(ctx, req, itsMemberOrAdmin)
	if err != nil {
		return nil, err
	}
	var p struct {
		Confirm bool `json:"confirm"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	// Held so that no resume starts an agent in the folder while it goes.
	unlock := s.lockLife(v.ID)
	defer unlock()
	if v, err = s.Get(ctx, v.ID); err != nil {
		return nil, err
	}
	if !over(v.State) {
		return nil, errNotOver
	}
	if !v.Isolated || v.Workdir == "" || v.Branch == "" {
		return nil, errNoTree
	}
	// A folder that was removed outside this method may since have gone to a later session
	// of the same name, whose worktree must not be touched.
	var later int
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT count(*) FROM sessions
		WHERE workdir = ? AND rowid > (SELECT rowid FROM sessions WHERE id = ?)`, v.Workdir, v.ID).Scan(&later); err != nil {
		return nil, fmt.Errorf("session: check the folder of a session: %w", err)
	}
	// A caller that gives up must not leave half a removal.
	ctx = context.WithoutCancel(ctx)
	if later > 0 {
		if err := s.forgetWorkdir(ctx, v.ID); err != nil {
			return nil, err
		}
		return nil, errNoTree
	}
	// An archived project's worktrees can be removed too.
	project := worktree.Project{ID: v.ProjectID}
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT path, default_branch FROM projects WHERE id = ?`, v.ProjectID).
		Scan(&project.Dir, &project.DefaultBranch); err != nil {
		return nil, fmt.Errorf("session: read the project: %w", err)
	}
	tree := worktree.Tree{Dir: v.Workdir, Branch: v.Branch, BaseBranch: v.BaseBranch, BaseCommit: v.BaseCommit}
	if err := s.cfg.Worktrees.Remove(ctx, project, tree, p.Confirm); err != nil {
		return nil, err
	}
	if err := s.forgetWorkdir(ctx, v.ID); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// forgetWorkdir records that a session's folder is gone, so that it is never taken for the
// folder of this session again: a resume is then refused.
func (s *Service) forgetWorkdir(ctx context.Context, id string) error {
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	v, err := scanSession(s.cfg.DB.QueryRowContext(ctx, `UPDATE sessions SET workdir = '', updated_at = ? WHERE id = ?
		RETURNING `+sessionColumns, s.cfg.Clock.Now().UnixMilli(), id))
	if err != nil {
		return err
	}
	s.notifyUpdated(ctx, v)
	return nil
}

// Watched returns the sessions whose worktrees are compared for overlapping files: every
// active one that has its own.
func (s *Service) Watched(ctx context.Context) ([]worktree.Watched, error) {
	active, err := s.Active(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []worktree.Watched
	for _, v := range active {
		// A starting session has no worktree yet.
		if !v.Isolated || v.Workdir == "" || v.BaseCommit == "" {
			continue
		}
		out = append(out, worktree.Watched{ID: v.ID, ProjectID: v.ProjectID, Tree: worktree.Tree{
			Dir: v.Workdir, Branch: v.Branch, BaseBranch: v.BaseBranch, BaseCommit: v.BaseCommit,
		}})
	}
	return out, nil
}

// OverlapsChanged tells the project of a session that its overlaps changed, so that the
// apps read it again.
func (s *Service) OverlapsChanged(sessionID string, _ []worktree.Overlap) {
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	v, err := s.Get(s.ctx, sessionID)
	if err != nil {
		if s.ctx.Err() == nil {
			s.log.Warn("a change of overlaps was not sent", "session_id", sessionID, "error", err)
		}
		return
	}
	s.notifyUpdated(s.ctx, v)
}

// TouchOnEdit calls touch for each event after which a session's files may have changed: a
// tool that finished or failed. The adapters' tool names are not known here, so every tool
// counts.
func (s *Service) TouchOnEdit(touch func(sessionID string)) {
	s.OnEvent(func(_ context.Context, v Session, _ int64, ev agent.Event) {
		if v.Isolated && (ev.Kind == "tool_finished" || ev.Kind == "tool_failed") {
			touch(v.ID)
		}
	})
}
