// The landing.* methods. The router has already checked the role and the access to the
// project. What only the session's member may do is checked here, with the member taken from
// the caller and never from the params.
package landing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

const (
	finishedKept = 30 * 24 * time.Hour // how long a finished entry is listed
	finishedMax  = 100                 // how many finished entries are listed
	// listFrame is one control frame (PROTOCOL 5) minus the JSON-RPC envelope around the
	// result.
	listFrame = 65514 - 256
)

var (
	errNotYours     = &rpc.Error{Code: -32000, DataCode: "permission_denied", Message: "Only the member of this session can do this."}
	errCannotCancel = &rpc.Error{Code: -32000, DataCode: "permission_denied", Message: "Only the member of this session or an admin can cancel this landing."}
	errPushing      = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "This landing is being pushed and can no longer be cancelled."}
	errFinished     = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "This landing is already finished."}
	errNotRetryable = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "Only a stopped or cancelled landing can be retried."}
	errNoWorktree   = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The worktree of this session is not there."}
)

// Register registers the landing methods on r, each behind the landing switch, and the
// landing_id scope resolver. The project_id and session_id resolvers are the ones the
// terminal module sets.
func (s *Service) Register(r *rpc.Router) {
	r.SetResolver("landing_id", s.target)
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.cfg.Features.Wrap(feature.Landing, h))
	}
	handle("landing.enqueue", s.handleEnqueue)
	handle("landing.list", s.handleList)
	handle("landing.cancel", s.handleCancel)
	handle("landing.retry", s.handleRetry)
	handle("landing.resolution.approve", s.handleApprove)
	handle("landing.continue", s.handleContinue)
}

// target names the project and the session of a landing. The session says who its member
// is.
func (s *Service) target(ctx context.Context, landingID string) (rpc.Target, error) {
	var t rpc.Target
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT s.project_id, s.id FROM landings l
		JOIN sessions s ON s.id = l.session_id WHERE l.id = ?`, landingID).Scan(&t.ProjectID, &t.SessionID)
	return t, err
}

// Enqueue puts the work of a session into its project's queue for the member memberID. How it
// lands is the project's landing setting as the server stores it; a project file does not
// override it.
func (s *Service) Enqueue(ctx context.Context, sessionID, memberID string) (Landing, error) {
	v, err := s.cfg.Sessions.Get(ctx, sessionID)
	if err != nil {
		return Landing{}, err
	}
	if memberID == "" || v.MemberID != memberID {
		return Landing{}, errNotYours
	}
	var mode string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT landing FROM projects WHERE id = ?`, v.ProjectID).Scan(&mode); err != nil {
		return Landing{}, fmt.Errorf("landing: read the project: %w", err)
	}
	if s.mode(mode) == nil {
		return Landing{}, errNotBuilt
	}
	if err := s.wantCommitted(ctx, v); err != nil {
		return Landing{}, err
	}
	return s.insert(ctx, Landing{ProjectID: v.ProjectID, SessionID: v.ID, Mode: mode})
}

// wantCommitted refuses a session without a branch of its own or with uncommitted changes.
func (s *Service) wantCommitted(ctx context.Context, v session.Session) error {
	if !v.Isolated || v.Branch == "" {
		return errNoBranch
	}
	if _, err := os.Stat(v.Workdir); errors.Is(err, fs.ErrNotExist) {
		return errNoWorktree
	}
	g, err := s.worktreeGit(v.Workdir)
	if err != nil {
		return err
	}
	changed, err := g.changed(ctx)
	if err != nil {
		return err
	}
	if len(changed) > 0 {
		return errDirty(len(changed))
	}
	return nil
}

// cancel ends an entry in cancelled. For an entry that holds the slot it stops the step, waits
// for it, and undoes the rebase before the move, after which the commit to go back to is gone.
// When the undo fails, cancel returns why, the entry keeps its state, and the worker ends it in
// cancelled later. Of a branch update only the update is cancelled: the entry is pr_open again.
func (s *Service) cancel(ctx context.Context, landingID string) error {
	// A caller that gives up must not leave half a cancel.
	ctx = context.WithoutCancel(ctx)
	cur, unmark, err := s.beginCancel(ctx, landingID)
	if err != nil || unmark == nil {
		return err
	}
	defer unmark()
	resolving, update := cur.State == StateResolving, cur.Detail.Update
	s.stopStep(landingID)
	if resolving {
		s.interruptAgent(ctx, cur.SessionID)
	}
	for {
		if cur, err = s.get(ctx, landingID); err != nil {
			return err
		}
		switch {
		case cur.State == StateCancelled:
			return nil
		case cur.State == StateLanded:
			return errFinished
		case busy(cur.State):
			if err := s.leave(ctx, cur, StateCancelled, cur.Detail); err != nil {
				return err
			}
		case update: // undone, and the pull request stays open
			return nil
		default: // the step, or an undo that was due, has ended its rebase
			err := s.move(ctx, cur.ID, cur.State, StateCancelled, cur.Detail)
			if !errors.Is(err, errMoved) {
				return err
			}
		}
	}
}

// beginCancel refuses what cannot be cancelled and moves an entry without a rebase of ours
// straight to cancelled. An entry that holds the slot it marks, so that it neither starts a
// step nor goes on to the push, and returns unmark for it.
func (s *Service) beginCancel(ctx context.Context, landingID string) (cur Landing, unmark func(), err error) {
	s.gate.Lock()
	defer s.gate.Unlock()
	for {
		if cur, err = s.get(ctx, landingID); err != nil {
			return cur, nil, err
		}
		switch cur.State {
		case StatePushing:
			return cur, nil, errPushing
		case StateLanded, StateCancelled:
			return cur, nil, errFinished
		}
		if busy(cur.State) {
			return cur, s.markCancelling(landingID), nil
		}
		// A worker may take a queued entry meanwhile, and then it is looked at again.
		err = s.move(ctx, cur.ID, cur.State, StateCancelled, cur.Detail)
		if !errors.Is(err, errMoved) {
			return cur, nil, err
		}
	}
}

// interruptAgent stops the turn that was asked to resolve a conflict, so that the agent does
// not go on editing a worktree whose rebase is being undone.
func (s *Service) interruptAgent(ctx context.Context, sessionID string) {
	agent, ok := s.cfg.Sessions.(interface {
		Interrupt(ctx context.Context, id string) (session.State, error)
	})
	if !ok {
		return
	}
	if _, err := agent.Interrupt(ctx, sessionID); err != nil {
		s.cfg.Logger.Warn("the agent was not interrupted", "session_id", sessionID, "error", err)
	}
}

// retry puts a stopped or cancelled entry at the end of the queue and counts the attempt.
func (s *Service) retry(ctx context.Context, l Landing) error {
	switch l.State {
	case StateChecksFailed, StateNeedsAttention, StateCancelled:
	default:
		return errNotRetryable
	}
	if s.mode(l.Mode) == nil {
		return errNotBuilt
	}
	ctx = context.WithoutCancel(ctx)
	if err := s.move(ctx, l.ID, l.State, StateQueued, Detail{}); err != nil {
		return err
	}
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE landings SET attempts = attempts + 1 WHERE id = ?`, l.ID); err != nil {
		return fmt.Errorf("landing: count the attempt: %w", err)
	}
	return nil
}

// wireLanding is a landing as protocol/schema/landing.json has it.
type wireLanding struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	Position  *int   `json:"position"`
	ProjectID string `json:"project_id"`
	SessionID string `json:"session_id"`
	Mode      string `json:"mode"`
	PRNumber  *int   `json:"pr_number"`
	Attempts  int    `json:"attempts"`
	Detail    Detail `json:"detail"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// withTimes reads the two times after what scanLanding reads.
type withTimes struct {
	row              interface{ Scan(...any) error }
	created, updated *int64
}

func (w withTimes) Scan(dest ...any) error {
	return w.row.Scan(append(dest, w.created, w.updated)...)
}

const wireColumns = landingColumns + `, created_at, updated_at`

func scanWire(row interface{ Scan(...any) error }) (wireLanding, error) {
	var created, updated int64
	l, err := scanLanding(withTimes{row, &created, &updated})
	if err != nil {
		return wireLanding{}, err
	}
	w := wireLanding{ID: l.ID, State: l.State, ProjectID: l.ProjectID, SessionID: l.SessionID, Mode: l.Mode,
		Attempts: l.Attempts, Detail: l.Detail, CreatedAt: created, UpdatedAt: updated}
	if l.Position > 0 {
		w.Position = &l.Position
	}
	if l.PRNumber > 0 {
		w.PRNumber = &l.PRNumber
	}
	return w, nil
}

// landingResult is the result of the methods that answer with one landing.
type landingResult struct {
	Landing wireLanding `json:"landing"`
}

func (s *Service) answer(ctx context.Context, landingID string) (any, error) {
	w, err := scanWire(s.cfg.DB.QueryRowContext(ctx, `SELECT `+wireColumns+` FROM landings WHERE id = ?`, landingID))
	if err != nil {
		return nil, err
	}
	return landingResult{w}, nil
}

func (s *Service) wireList(ctx context.Context, query string, args ...any) ([]wireLanding, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("landing: list landings: %w", err)
	}
	defer rows.Close()
	var list []wireLanding
	for rows.Next() {
		w, err := scanWire(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("landing: list landings: %w", err)
	}
	return list, nil
}

// shortened is w without the long parts of its detail.
func shortened(w wireLanding) wireLanding {
	w.Detail = Detail{Reason: w.Detail.Reason, Dirty: w.Detail.Dirty, ExitCode: w.Detail.ExitCode,
		DiffCut: w.Detail.Diff != ""}
	return w
}

// listedSize is how many bytes w takes in a list, its comma included.
func listedSize(w wireLanding) (int, error) {
	b, err := json.Marshal(w)
	if err != nil {
		return 0, fmt.Errorf("landing: encode a landing: %w", err)
	}
	return len(b) + 1, nil
}

// fitList joins the open and the finished entries into one list that fits a control frame. An
// open entry loses the long parts of its detail when it would leave no room for the open ones
// after it; finished entries are left out from the oldest on.
func fitList(open, finished []wireLanding) ([]wireLanding, error) {
	// The room that the open entries not yet added need at least.
	rest := 0
	for _, w := range open {
		n, err := listedSize(shortened(w))
		if err != nil {
			return nil, err
		}
		rest += n
	}
	list := []wireLanding{}
	size := len(`{"landings":[]}`)
	// add appends w when it fits and leaves reserved bytes free.
	add := func(w wireLanding, reserved int) (bool, error) {
		n, err := listedSize(w)
		if err != nil || size+n+reserved > listFrame {
			return false, err
		}
		size += n
		list = append(list, w)
		return true, nil
	}
	for _, w := range open {
		short := shortened(w)
		n, err := listedSize(short)
		if err != nil {
			return nil, err
		}
		rest -= n
		ok, err := add(w, rest)
		if err == nil && !ok {
			ok, err = add(short, 0)
		}
		if err != nil || !ok {
			return list, err
		}
	}
	for _, w := range finished {
		if ok, err := add(w, 0); err != nil || !ok {
			return list, err
		}
	}
	return list, nil
}

// caller is who sent the request.
func caller(req *rpc.Request) (rpc.Caller, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok || c.MemberID() == "" {
		return nil, errNotYours
	}
	return c, nil
}

// named reads the landing that the params name.
func (s *Service) named(ctx context.Context, req *rpc.Request) (Landing, error) {
	var p struct {
		LandingID string `json:"landing_id"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return Landing{}, err
	}
	return s.get(ctx, p.LandingID)
}

// own reads the landing that the params name and the member who asks, who has to be the
// member of its session.
func (s *Service) own(ctx context.Context, req *rpc.Request) (Landing, string, error) {
	c, err := caller(req)
	if err != nil {
		return Landing{}, "", err
	}
	l, err := s.named(ctx, req)
	if err != nil {
		return Landing{}, "", err
	}
	v, err := s.cfg.Sessions.Get(ctx, l.SessionID)
	if err != nil {
		return Landing{}, "", err
	}
	if v.MemberID != c.MemberID() {
		return Landing{}, "", errNotYours
	}
	return l, c.MemberID(), nil
}

func (s *Service) handleEnqueue(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := caller(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, err
	}
	l, err := s.Enqueue(ctx, p.SessionID, c.MemberID())
	if err != nil {
		return nil, err
	}
	return s.answer(ctx, l.ID)
}

func (s *Service) handleList(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, err
	}
	// The entry that is being landed comes first, then the waiting ones, then the stopped ones.
	open, err := s.wireList(ctx, `SELECT `+wireColumns+` FROM landings
		WHERE project_id = ? AND state NOT IN ('landed', 'cancelled')
		ORDER BY CASE WHEN state IN `+busyList+` THEN 0 WHEN state = 'queued' THEN 1 ELSE 2 END,
			position, created_at DESC, id DESC`, p.ProjectID)
	if err != nil {
		return nil, err
	}
	finished, err := s.wireList(ctx, `SELECT `+wireColumns+` FROM landings
		WHERE project_id = ? AND state IN ('landed', 'cancelled') AND updated_at >= ?
		ORDER BY updated_at DESC, id DESC LIMIT ?`,
		p.ProjectID, s.cfg.Clock.Now().Add(-finishedKept).UnixMilli(), finishedMax)
	if err != nil {
		return nil, err
	}
	list, err := fitList(open, finished)
	if err != nil {
		return nil, err
	}
	return struct {
		Landings []wireLanding `json:"landings"`
	}{list}, nil
}

func (s *Service) handleCancel(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := caller(req)
	if err != nil {
		return nil, err
	}
	l, err := s.named(ctx, req)
	if err != nil {
		return nil, err
	}
	if c.Role() < rpc.RoleAdmin {
		v, err := s.cfg.Sessions.Get(ctx, l.SessionID)
		if err != nil {
			return nil, err
		}
		if v.MemberID != c.MemberID() {
			return nil, errCannotCancel
		}
	}
	if err := s.cancel(ctx, l.ID); err != nil {
		return nil, err
	}
	return s.answer(ctx, l.ID)
}

func (s *Service) handleRetry(ctx context.Context, req *rpc.Request) (any, error) {
	// A retry can prompt the session's agent, so it is for the session's member, as enqueue is.
	l, _, err := s.own(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := s.retry(ctx, l); err != nil {
		return nil, err
	}
	return s.answer(ctx, l.ID)
}

func (s *Service) handleApprove(ctx context.Context, req *rpc.Request) (any, error) {
	l, memberID, err := s.own(ctx, req)
	if err != nil {
		return nil, err
	}
	var p struct {
		Approve bool `json:"approve"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, err
	}
	res, err := s.approve(ctx, l, memberID, p.Approve)
	if err != nil {
		return nil, err
	}
	state := StateChecking
	if res != next {
		cur, err := s.get(ctx, l.ID)
		if err != nil {
			return nil, err
		}
		state = cur.State
	}
	return struct {
		State string `json:"state"`
	}{state}, nil
}

func (s *Service) handleContinue(ctx context.Context, req *rpc.Request) (any, error) {
	l, memberID, err := s.own(ctx, req)
	if err != nil {
		return nil, err
	}
	if _, err := s.stashAndContinue(ctx, l, memberID); err != nil {
		return nil, err
	}
	return s.answer(ctx, l.ID)
}
