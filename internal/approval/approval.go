// Package approval holds an agent's permission requests until the session's member answers
// them (F-15), and serves approval.decide. No path here allows without a stored decision.
package approval

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

// The values of agent.Decision.Behavior. behaviorTerminal leaves the question to the
// agent's own prompt.
const (
	behaviorAllow    = "allow"
	behaviorDeny     = "deny"
	behaviorTerminal = "terminal"
)

// The states of an approval row.
const (
	statePending  = "pending"
	stateAllowed  = "allowed"
	stateDenied   = "denied"
	stateDeferred = "deferred"
	stateExpired  = "expired"
)

const (
	editableTool = "Bash"         // the only tool whose input a member may edit
	planTool     = "ExitPlanMode" // the only tool whose allow may choose a mode
	maxMessage   = 2000           // characters of a deny message, and of an answer in own words
	lifetime     = 24 * time.Hour
	endTimeout   = 5 * time.Second // for the writes of an ending that no caller waits for
)

const serverError = -32000

var (
	errUnavailable = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This is not available on this server yet."}
	errDenied      = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "You do not have access to this."}
	errSuggestion  = invalid("There is no suggestion with that number.")
	errInput       = invalid("Only the input of a shell command can be edited.")
	errMode        = invalid("Only a plan can be answered with a mode.")
	errMessage     = invalid("The message is longer than 2,000 characters.")
	errAnswers     = invalid("Answer every question first.")
	errOther       = invalid("The answer is longer than 2,000 characters.")
	errDecision    = invalid("The parameters are not valid for this method.")

	errRequest = errors.New("approval: the request has no id or no event of its own")
	errClosed  = errors.New("approval: the service is closed")
	errPending = errors.New("approval: the request is still pending")
	errNoAudit = errors.New("approval: the audit recorder cannot write inside a transaction")
)

func invalid(message string) *rpc.Error {
	return &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: message}
}

// conflict tells a late caller what was applied.
func conflict(state string) *rpc.Error {
	return &rpc.Error{Code: serverError, DataCode: "conflict", Message: "This approval is already " + state + "."}
}

// txRecorder is the part of *audit.Log that writes an entry inside a transaction, so that
// a decision and its entry are stored together or not at all.
type txRecorder interface {
	RecordTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error
}

// Config configures the service. DB, Notifier and Audit are required.
type Config struct {
	DB       *sql.DB
	Clock    clock.Clock   // nil: the real clock
	IDs      *id.Generator // nil: a generator on Clock
	Logger   *slog.Logger  // nil: logs nowhere
	Notifier rpc.Notifier
	Features *feature.Set // nil: every switch is off
	// Audit must also have the RecordTx method of *audit.Log, or every decision fails.
	Audit  audit.Recorder
	Masker *redact.Masker // nil: a masker of its own
}

// waiter is one Ask that waits.
type waiter struct {
	sessionID string
	req       agent.ApprovalRequest
	answer    chan agent.Decision // buffered; gets one value, as the waiter leaves the map
}

// Service is the approval service.
type Service struct {
	cfg Config

	// mu is held over every change of an approval's state made here, together with its
	// notification and the release of its waiter.
	mu      sync.Mutex
	waiters map[string]*waiter // by approval id
	closed  bool
	done    chan struct{}  // closed by Close
	wg      sync.WaitGroup // the Ask calls that wait
}

// New returns the service. It starts nothing. With the sessions switch on, it first defers
// the requests an earlier run left pending: nobody waits for them any more.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Notifier == nil || cfg.Audit == nil {
		return nil, errors.New("approval: DB, Notifier and Audit are required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.IDs == nil {
		cfg.IDs = id.NewGenerator(cfg.Clock.Now)
	}
	if cfg.Features == nil {
		cfg.Features = feature.New(nil, cfg.Logger)
	}
	if cfg.Masker == nil {
		cfg.Masker = redact.New()
	}
	if cfg.Features.On(feature.Sessions) {
		if _, err := cfg.DB.ExecContext(context.Background(), `UPDATE approvals SET state = ?, decided_at = ? WHERE state = ?`,
			stateDeferred, cfg.Clock.Now().UnixMilli(), statePending); err != nil {
			return nil, fmt.Errorf("approval: defer the requests of the last run: %w", err)
		}
	}
	return &Service{cfg: cfg, waiters: map[string]*waiter{}, done: make(chan struct{})}, nil
}

// Register registers approval.decide on r behind the sessions switch, and the approval_id
// scope resolver: an approval belongs to the project and the session that asked for it.
func (s *Service) Register(r *rpc.Router) {
	r.SetResolver("approval_id", s.resolve)
	r.Register("approval.decide", s.cfg.Features.Wrap(feature.Sessions, s.handleDecide))
}

func (s *Service) resolve(ctx context.Context, approvalID string) (rpc.Target, error) {
	var t rpc.Target
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT s.project_id, s.id FROM approvals a
		JOIN sessions s ON s.id = a.session_id WHERE a.id = ?`, approvalID).Scan(&t.ProjectID, &t.SessionID)
	return t, err
}

type decideParams struct {
	ApprovalID string          `json:"approval_id"`
	Decision   string          `json:"decision"`
	Input      json.RawMessage `json:"input"`
	Suggestion *int            `json:"suggestion"`
	Message    string          `json:"message"`
	Stop       bool            `json:"stop"`
	Mode       string          `json:"permission_mode"`
}

type decideResult struct {
	State string `json:"state"`
}

type resolved struct {
	ApprovalID string  `json:"approval_id"`
	State      string  `json:"state"`
	ByDevice   *string `json:"by_device"`
}

// handleDecide serves approval.decide. Only the member of the session may decide, whatever
// the role of anyone else.
func (s *Service) handleDecide(ctx context.Context, req *rpc.Request) (any, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok || c.MemberID() == "" || c.DeviceID() == "" && !rpc.IsLocal(c) {
		return nil, errDenied
	}
	var p decideParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errDecision
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var state, projectID, memberID, sessionState string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT a.state, s.project_id, s.member_id, s.state FROM approvals a
		JOIN sessions s ON s.id = a.session_id WHERE a.id = ?`, p.ApprovalID).
		Scan(&state, &projectID, &memberID, &sessionState); err != nil {
		return nil, fmt.Errorf("approval: read the request: %w", err)
	}
	if memberID != c.MemberID() {
		return nil, errDenied
	}
	w := s.waiters[p.ApprovalID]
	over := sessionState == string(session.StateEnded) || sessionState == string(session.StateFailed)
	// A request that nobody waits for, or whose session is over, takes no decision.
	if state != statePending || w == nil || over {
		if state == statePending || w != nil {
			var err error
			if state, err = s.closeLocked(ctx, p.ApprovalID, stateDeferred); err != nil {
				return nil, err
			}
		}
		return nil, conflict(state)
	}

	decision, next, err := decisionOf(p, w.req)
	if err != nil {
		return nil, err
	}
	changed, err := s.store(ctx, p, next, c)
	if err != nil {
		return nil, err
	}
	if !changed {
		// Another part of the daemon closed the row in the meantime.
		if state, err = s.closeLocked(ctx, p.ApprovalID, stateDeferred); err != nil {
			return nil, err
		}
		return nil, conflict(state)
	}
	device := s.deviceName(ctx, c.DeviceID())
	if rpc.IsLocal(c) {
		name := rpc.LocalDevice
		device = &name
	}
	s.notifyResolved(ctx, projectID, p.ApprovalID, next, device)
	s.releaseLocked(p.ApprovalID, decision)
	return decideResult{State: next}, nil
}

// decisionOf checks p against the request and returns the decision for the agent and the
// state of the row.
func decisionOf(p decideParams, req agent.ApprovalRequest) (agent.Decision, string, error) {
	switch p.Decision {
	case "allow":
		d := agent.Decision{Behavior: behaviorAllow}
		if len(req.Questions) > 0 {
			var err error
			if d.Answers, err = answersOf(p.Input, req.Questions); err != nil {
				return agent.Decision{}, "", err
			}
			return d, stateAllowed, nil
		}
		if len(p.Input) > 0 {
			if req.Tool != editableTool {
				return agent.Decision{}, "", errInput
			}
			d.UpdatedInput = p.Input
		}
		if p.Mode != "" {
			if req.Tool != planTool {
				return agent.Decision{}, "", errMode
			}
			d.PermissionMode = p.Mode
		}
		return d, stateAllowed, nil
	case "allow_always":
		if len(req.Questions) > 0 {
			return agent.Decision{}, "", errAnswers
		}
		// The list may have gaps, so the number is matched, not the position.
		if p.Suggestion == nil || !slices.ContainsFunc(req.Suggestions, func(g agent.Suggestion) bool { return g.Index == *p.Suggestion }) {
			return agent.Decision{}, "", errSuggestion
		}
		return agent.Decision{Behavior: behaviorAllow, Suggestion: p.Suggestion}, stateAllowed, nil
	case "deny":
		if utf8.RuneCountInString(p.Message) > maxMessage {
			return agent.Decision{}, "", errMessage
		}
		return agent.Decision{Behavior: behaviorDeny, Message: p.Message, Interrupt: p.Stop}, stateDenied, nil
	case "defer_to_terminal":
		return agent.Decision{Behavior: behaviorTerminal}, stateDeferred, nil
	}
	return agent.Decision{}, "", errDecision
}

// answersOf reads {"answers":[{"options":[0],"other":"..."}]}, one entry for each question
// in their order. An option is named by its position, because the texts that a client was
// shown may be masked. A question takes one option or the member's own words; one that
// allows several takes any number of options, with own words or without.
func answersOf(input json.RawMessage, questions []agent.Question) ([]agent.Answer, error) {
	var in struct {
		Answers []struct {
			Options []int  `json:"options"`
			Other   string `json:"other"`
		} `json:"answers"`
	}
	if json.Unmarshal(input, &in) != nil || len(in.Answers) != len(questions) {
		return nil, errAnswers
	}
	out := make([]agent.Answer, len(questions))
	for i, q := range questions {
		picked := slices.Clone(in.Answers[i].Options)
		slices.Sort(picked)
		other := strings.TrimSpace(in.Answers[i].Other)
		if utf8.RuneCountInString(other) > maxMessage {
			return nil, errOther
		}
		n := len(picked)
		if other != "" {
			n++
		}
		if n == 0 || n > 1 && !q.Multiple ||
			len(slices.Compact(slices.Clone(picked))) != len(picked) ||
			len(picked) > 0 && (picked[0] < 0 || picked[len(picked)-1] >= len(q.Options)) {
			return nil, errAnswers
		}
		out[i] = agent.Answer{Options: picked, Other: other}
	}
	return out, nil
}

// store writes the decision and its audit entry in one transaction. changed is false when
// the row was no longer pending. On an error nothing is stored.
func (s *Service) store(ctx context.Context, p decideParams, state string, c rpc.Caller) (changed bool, err error) {
	recorder, ok := s.cfg.Audit.(txRecorder)
	if !ok {
		return false, errNoAudit
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("approval: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var tool string
	err = tx.QueryRowContext(ctx, `UPDATE approvals SET state = ?, decision = ?, decided_by = NULLIF(?, ''), decided_at = ?
		WHERE id = ? AND state = ? RETURNING tool_name`,
		state, p.Decision, c.DeviceID(), s.cfg.Clock.Now().UnixMilli(), p.ApprovalID, statePending).Scan(&tool)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("approval: store the decision: %w", err)
	}
	if err := recorder.RecordTx(ctx, tx, audit.Entry{
		MemberID: c.MemberID(), DeviceID: c.DeviceID(), Action: "approval.decide", Target: p.ApprovalID,
		Detail: map[string]string{"tool": tool, "decision": p.Decision},
	}); err != nil {
		return false, fmt.Errorf("approval: audit: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("approval: commit: %w", err)
	}
	return true, nil
}

// deviceName is the name of a device, or nil when it cannot be read.
func (s *Service) deviceName(ctx context.Context, deviceID string) *string {
	var name string
	if err := s.cfg.DB.QueryRowContext(context.WithoutCancel(ctx), `SELECT name FROM devices WHERE id = ?`, deviceID).Scan(&name); err != nil {
		return nil
	}
	return &name
}

func (s *Service) notifyResolved(ctx context.Context, projectID, approvalID, state string, byDevice *string) {
	// What is committed is sent, even when the caller has given up.
	s.cfg.Notifier.Notify(context.WithoutCancel(ctx), "approval.resolved",
		resolved{ApprovalID: approvalID, State: state, ByDevice: byDevice},
		rpc.Audience{Kind: rpc.AudienceProject, ProjectID: projectID})
}

// releaseLocked answers the waiter of a request, when there is one. The caller holds mu.
func (s *Service) releaseLocked(approvalID string, d agent.Decision) {
	if w := s.waiters[approvalID]; w != nil {
		delete(s.waiters, approvalID)
		w.answer <- d
	}
}

// closeLocked ends a request that no member decided: it moves a pending row to state, sends
// approval.resolved with the state the row then has, and sends the waiter to the terminal.
// The waiter is released even when the row cannot be written. The caller holds mu.
func (s *Service) closeLocked(ctx context.Context, approvalID, state string) (string, error) {
	defer s.releaseLocked(approvalID, agent.Decision{Behavior: behaviorTerminal})
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
	defer cancel()
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE approvals SET state = ?, decided_at = ? WHERE id = ? AND state = ?`,
		state, s.cfg.Clock.Now().UnixMilli(), approvalID, statePending); err != nil {
		return "", fmt.Errorf("approval: close the request: %w", err)
	}
	var final, projectID string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT a.state, s.project_id FROM approvals a
		JOIN sessions s ON s.id = a.session_id WHERE a.id = ?`, approvalID).Scan(&final, &projectID); err != nil {
		return "", fmt.Errorf("approval: read the closed request: %w", err)
	}
	s.notifyResolved(ctx, projectID, approvalID, final, nil)
	return final, nil
}

// Ask holds req of the session sess until it is answered: by a member's decision, by the
// end of ctx (the hook client left), after 24 hours, by Withdraw or by Close. When Ask
// returns the row is no longer pending, unless it could not be written. Every other ending
// than a decision, and every error, gives the terminal behavior.
//
// The approval_requested event is already stored. The session.ApprovalCard of ctx names it,
// whatever req.ID and req.Seq hold; without a card, req.ID and req.Seq do. A request that
// lacks them is refused. Before Ask returns it sets the card's State and ByDevice from the
// stored row, never from the decision: a card whose row cannot confirm an ending says
// deferred, by no device.
func (s *Service) Ask(ctx context.Context, sess session.Session, req agent.ApprovalRequest) (agent.Decision, error) {
	card := session.ApprovalCardFrom(ctx)
	if card != nil {
		req.ID, req.Seq = card.ID, card.Seq
		card.State, card.ByDevice = stateDeferred, ""
	}
	terminal := agent.Decision{Behavior: behaviorTerminal}
	if !s.cfg.Features.On(feature.Sessions) {
		return terminal, errUnavailable
	}
	w, timer, err := s.open(ctx, sess, req)
	if err != nil {
		return terminal, err
	}
	defer s.wg.Done()
	if card != nil {
		// This runs once mu is released, and Close still waits for it.
		defer s.fillCard(ctx, card)
	}
	defer timer.Stop()

	var state string
	select {
	case d := <-w.answer:
		return d, nil
	case <-ctx.Done():
		state = stateDeferred
	case <-s.done:
		state = stateDeferred
	case <-timer.C():
		state = stateExpired
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// A decision that came first stands: its waiter has already left the map.
	if s.waiters[req.ID] == w {
		if _, err := s.closeLocked(ctx, req.ID, state); err != nil {
			s.cfg.Logger.Warn("an approval was not closed", "approval_id", req.ID, "error", err)
			<-w.answer
			return terminal, err
		}
	}
	return <-w.answer, nil
}

// fillCard copies the ending of the stored row to card. A decision without a device was made
// with the command line on the server. A row that is missing, unreadable or
// still pending leaves the card as it is.
func (s *Service) fillCard(ctx context.Context, card *session.ApprovalCard) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
	defer cancel()
	var state, device string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT a.state,
		CASE WHEN a.decided_by IS NULL AND a.state IN ('allowed', 'denied') THEN ? ELSE COALESCE(d.name, '') END
		FROM approvals a LEFT JOIN devices d ON d.id = a.decided_by WHERE a.id = ?`, rpc.LocalDevice, card.ID).Scan(&state, &device)
	if err == nil {
		switch state {
		case stateAllowed, stateDenied, stateDeferred, stateExpired:
			card.State, card.ByDevice = state, device
			return
		}
		err = errPending
	}
	s.cfg.Logger.Warn("the ending of an approval was not confirmed", "approval_id", card.ID, "error", err)
}

// open stores the pending row of req, registers its waiter and announces it. On success the
// call is counted in wg.
func (s *Service) open(ctx context.Context, sess session.Session, req agent.ApprovalRequest) (*waiter, clock.Timer, error) {
	if !id.Valid(req.ID) || req.Seq < 1 {
		return nil, nil, errRequest
	}
	var payload string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT payload FROM session_events
		WHERE session_id = ? AND seq = ? AND kind = 'approval_requested'`, sess.ID, req.Seq).Scan(&payload); err != nil {
		return nil, nil, fmt.Errorf("approval: read the event of the request: %w", err)
	}
	// The stored event is already masked and cut; it is what clients are shown.
	var event struct {
		ApprovalID  string          `json:"approval_id"`
		Suggestions json.RawMessage `json:"suggestions"`
	}
	if json.Unmarshal([]byte(payload), &event) != nil || event.ApprovalID != req.ID {
		return nil, nil, errRequest
	}
	suggestions := string(event.Suggestions)
	if suggestions == "" || suggestions == "null" {
		suggestions = "[]"
	}
	input := s.cfg.Masker.Mask(ctx, sess.ProjectID, sess.MemberID, req.Input)

	// The lock is held from before the insert, so no decision finds the row without its
	// waiter, and none is announced before the request is.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, errClosed
	}
	if _, err := s.cfg.DB.ExecContext(ctx, `INSERT INTO approvals (id, session_id, seq, tool_name, tool_input, suggestions, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		req.ID, sess.ID, req.Seq, req.Tool, string(input), suggestions, statePending, s.cfg.Clock.Now().UnixMilli()); err != nil {
		return nil, nil, fmt.Errorf("approval: store the request: %w", err)
	}
	w := &waiter{sessionID: sess.ID, req: req, answer: make(chan agent.Decision, 1)}
	s.waiters[req.ID] = w
	s.wg.Add(1)
	timer := s.cfg.Clock.NewTimer(lifetime)
	s.cfg.Notifier.Notify(context.WithoutCancel(ctx), "approval.requested", json.RawMessage(payload),
		rpc.Audience{Kind: rpc.AudienceProject, ProjectID: sess.ProjectID})
	return w, timer, nil
}

// Withdraw ends the pending requests of a session as deferred. The reason is not kept.
func (s *Service) Withdraw(ctx context.Context, sessionID, reason string) {
	if !s.cfg.Features.On(feature.Sessions) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids, err := s.pendingOf(context.WithoutCancel(ctx), sessionID)
	if err != nil {
		s.cfg.Logger.Warn("the approvals of a session were not read", "session_id", sessionID, "error", err)
	}
	// A waiter whose row something else already closed is released too.
	for approvalID, w := range s.waiters {
		if w.sessionID == sessionID && !slices.Contains(ids, approvalID) {
			ids = append(ids, approvalID)
		}
	}
	for _, approvalID := range ids {
		if _, err := s.closeLocked(ctx, approvalID, stateDeferred); err != nil {
			s.cfg.Logger.Warn("an approval was not closed", "approval_id", approvalID, "error", err)
		}
	}
}

func (s *Service) pendingOf(ctx context.Context, sessionID string) ([]string, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id FROM approvals WHERE session_id = ? AND state = ?`, sessionID, statePending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var approvalID string
		if err := rows.Scan(&approvalID); err != nil {
			return ids, err
		}
		ids = append(ids, approvalID)
	}
	return ids, rows.Err()
}

// Close releases every waiting request as deferred and returns when their rows are written.
func (s *Service) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.done)
	}
	s.mu.Unlock()
	s.wg.Wait()
	return nil
}
