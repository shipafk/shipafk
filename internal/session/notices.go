// The pushes that call a session's member back. An approval has its own notification, under
// the approval's id, which is withdrawn from all the member's devices once the approval is no
// longer pending. What a turn, the agent's wait and the end of a session send goes under the
// session's id, so that a newer one replaces an older one. Which devices a push reaches is
// the push sender's decision: it knows the toggles and the quiet hours.
//
// A push holds the session's name, one short sentence with the project and, for an approval,
// the tool, and ids. It never holds a command, a file or anything the agent wrote, and no
// error or log line here holds a push.
//
// The landing of a session calls its member back through NotifyLanding. A resolution that
// waits for review has a notification under the landing's id, which is withdrawn like an
// approval's; the other states of a landing go under the session's id.
//
// Everything is kept in memory: who looked at a session, when its member last prompted it and
// which approvals and reviews were announced.
package session

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	viewingFor  = 30 * time.Second // how long a request for a session's events counts as viewing
	promptQuiet = 10 * time.Second // a turn that ends this soon after a prompt sends nothing

	noticeTTL     = time.Hour
	noticeTimeout = time.Second // a callback must not block its caller for longer
	noticeTitle   = 100         // characters of the session's name
	noticeTool    = 80          // characters of a tool name
)

// The push categories this file sends.
const (
	categoryApproval   = "approval"
	categoryNeedsInput = "needs_input"
	categoryFinished   = "finished"
	categoryFailed     = "failed"
)

type viewKey struct{ sessionID, memberID string }

// notices is what the pushes of one service keep.
type notices struct {
	s *Service

	mu        sync.Mutex
	viewed    map[viewKey]time.Time
	prompted  map[string]time.Time // by session id
	announced map[string][]string  // approval ids by session id, until they are withdrawn
	reviews   map[string]bool      // landing ids whose review was announced
}

// noticeBoards holds the notices of each service that sends pushes, until it is closed.
var noticeBoards sync.Map // *Service to *notices

// startNotices connects the pushes to the sessions. Without a push sender, or with the
// sessions switch off, it connects nothing.
func (s *Service) startNotices() {
	if s.cfg.Push == nil || !s.cfg.Features.On(feature.Sessions) {
		return
	}
	n := &notices{
		s: s, viewed: map[viewKey]time.Time{}, prompted: map[string]time.Time{}, announced: map[string][]string{},
		reviews: map[string]bool{},
	}
	noticeBoards.Store(s, n)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		<-s.ctx.Done()
		noticeBoards.Delete(s)
	}()
	s.OnEvent(n.event)
	s.OnState(n.state)
}

// NotifyLanding tells the member of a session that its landing is now in state: landed,
// awaiting_review, checks_failed or needs_attention send a push, and leaving awaiting_review
// withdraws that review's notification. It does nothing when no push is sent.
func (s *Service) NotifyLanding(ctx context.Context, sessionID, landingID, state string) {
	board, ok := noticeBoards.Load(s)
	if !ok {
		return
	}
	n := board.(*notices)

	review := state == "awaiting_review"
	n.mu.Lock()
	announced := n.reviews[landingID]
	if review {
		n.reviews[landingID] = true
	} else {
		delete(n.reviews, landingID)
	}
	n.mu.Unlock()

	category, what, collapse := categoryFinished, "", sessionID
	switch state {
	case "landed":
		what = "The work landed"
	case "awaiting_review":
		category, what, collapse = categoryApproval, "A conflict resolution needs your approval", landingID
	case "checks_failed":
		what = "The checks failed while landing"
	case "needs_attention":
		what = "A landing needs your attention"
	}
	withdraw := announced && !review
	if what == "" && !withdraw {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, noticeTimeout)
	defer cancel()
	v, err := s.Get(ctx, sessionID)
	if err != nil {
		s.log.Warn("a push was not sent", "session_id", sessionID, "error", err)
		return
	}
	if withdraw {
		n.withdraw(ctx, v, landingID)
	}
	if what != "" {
		n.send(ctx, v, category, what, collapse, map[string]string{"session_id": sessionID, "landing_id": landingID})
	}
}

// RecordViewing registers session.events on r again, with a handler that also notes who
// looks at which session. Call it after RegisterEventMethods, whose handler it replaces. It
// does nothing when no push is sent.
func (s *Service) RecordViewing(r *rpc.Router) {
	board, ok := noticeBoards.Load(s)
	if !ok {
		return
	}
	n := board.(*notices)
	r.Register("session.events", s.cfg.Features.Wrap(feature.Sessions, func(ctx context.Context, req *rpc.Request) (any, error) {
		out, err := s.handleEvents(ctx, req)
		if err != nil {
			return nil, err
		}
		var p struct {
			SessionID string `json:"session_id"`
		}
		if c, ok := req.Principal.(rpc.Caller); ok && json.Unmarshal(req.Params, &p) == nil {
			n.saw(p.SessionID, c.MemberID())
		}
		return out, nil
	}))
}

func (n *notices) saw(sessionID, memberID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := n.s.cfg.Clock.Now()
	for k, at := range n.viewed {
		if now.Sub(at) > viewingFor {
			delete(n.viewed, k)
		}
	}
	n.viewed[viewKey{sessionID, memberID}] = now
}

// viewing says whether a device of the session's member asked for its events just now.
func (n *notices) viewing(v Session) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	at, ok := n.viewed[viewKey{v.ID, v.MemberID}]
	return ok && n.s.cfg.Clock.Now().Sub(at) <= viewingFor
}

// event is the OnEvent callback.
func (n *notices) event(ctx context.Context, v Session, _ int64, ev agent.Event) {
	var p struct {
		ApprovalID string `json:"approval_id"`
		Tool       string `json:"tool"`
		Reason     string `json:"reason"`
	}
	switch ev.Kind {
	case "user_prompt":
		n.mu.Lock()
		defer n.mu.Unlock()
		n.prompted[v.ID] = n.s.cfg.Clock.Now()
	case "approval_requested":
		if json.Unmarshal(ev.Payload, &p) != nil || p.ApprovalID == "" {
			return
		}
		n.mu.Lock()
		n.announced[v.ID] = append(n.announced[v.ID], p.ApprovalID)
		n.mu.Unlock()
		tool := clip(p.Tool, noticeTool)
		if tool == "" {
			tool = "A tool"
		}
		what := tool + " needs your approval"
		if ev.Question {
			what = "The agent has a question"
		}
		ctx, cancel := context.WithTimeout(ctx, noticeTimeout)
		defer cancel()
		n.send(ctx, v, categoryApproval, what, p.ApprovalID,
			map[string]string{"session_id": v.ID, "approval_id": p.ApprovalID})
	case "approval_resolved":
		if json.Unmarshal(ev.Payload, &p) != nil || !n.forget(v.ID, p.ApprovalID) {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, noticeTimeout)
		defer cancel()
		n.withdraw(ctx, v, p.ApprovalID)
	case "turn_finished":
		n.turnEnded(ctx, v, categoryFinished, "The turn finished")
	case "turn_failed":
		// The daemon writes this reason when it parks a session to restart, and resumes it
		// by itself.
		if json.Unmarshal(ev.Payload, &p) == nil && p.Reason == interruptedReason {
			return
		}
		n.turnEnded(ctx, v, categoryFailed, "A turn failed")
	case "needs_input":
		n.tell(ctx, v, categoryNeedsInput, "The agent is waiting for you")
	}
}

// state is the OnState callback. A session that is parked or over has no approval that is
// still pending, and no event may follow to say so.
func (n *notices) state(ctx context.Context, _ State, now Session) {
	if now.State != StateParked && !over(now.State) {
		return
	}
	n.withdrawAll(ctx, now)
	switch now.State {
	case StateEnded:
		n.tell(ctx, now, categoryFinished, "The session ended")
	case StateFailed:
		n.tell(ctx, now, categoryFailed, "The session failed")
	}
	if over(now.State) {
		n.mu.Lock()
		defer n.mu.Unlock()
		delete(n.prompted, now.ID)
		delete(n.viewed, viewKey{now.ID, now.MemberID})
	}
}

// turnEnded sends the push of a turn's end, unless the member has only just prompted.
func (n *notices) turnEnded(ctx context.Context, v Session, category, what string) {
	n.mu.Lock()
	at, ok := n.prompted[v.ID]
	n.mu.Unlock()
	if ok && n.s.cfg.Clock.Now().Sub(at) <= promptQuiet {
		return
	}
	n.tell(ctx, v, category, what)
}

// tell sends a push that goes under the session's id.
func (n *notices) tell(ctx context.Context, v Session, category, what string) {
	ctx, cancel := context.WithTimeout(ctx, noticeTimeout)
	defer cancel()
	n.send(ctx, v, category, what, v.ID, map[string]string{"session_id": v.ID})
}

// send pushes "<what> in <project>." to the devices of the session's member, unless one of
// them is viewing the session.
func (n *notices) send(ctx context.Context, v Session, category, what, collapse string, ids map[string]string) {
	if n.viewing(v) {
		return
	}
	devices, err := n.devices(ctx, v.MemberID)
	if err != nil {
		n.s.log.Warn("a push was not sent", "session_id", v.ID, "category", category, "error", err)
		return
	}
	if len(devices) == 0 {
		return
	}
	var project string
	if err := n.s.cfg.DB.QueryRowContext(ctx, `SELECT name FROM projects WHERE id = ?`, v.ProjectID).Scan(&project); err == nil {
		what += " in " + clip(project, noticeTitle)
	}
	if err := n.s.cfg.Push.Notify(ctx, devices, category, push.Content{
		Title: clip(v.Name, noticeTitle), Body: what + ".", IDs: ids, Collapse: collapse, TTL: noticeTTL,
	}); err != nil {
		n.s.log.Warn("a push was not sent", "session_id", v.ID, "category", category, "error", err)
	}
}

// forget drops an announced approval and says whether it was there.
func (n *notices) forget(sessionID, approvalID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	list := n.announced[sessionID]
	i := slices.Index(list, approvalID)
	if i < 0 {
		return false
	}
	if list = slices.Delete(list, i, i+1); len(list) == 0 {
		delete(n.announced, sessionID)
	} else {
		n.announced[sessionID] = list
	}
	return true
}

func (n *notices) withdrawAll(ctx context.Context, v Session) {
	n.mu.Lock()
	list := n.announced[v.ID]
	delete(n.announced, v.ID)
	n.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, noticeTimeout)
	defer cancel()
	for _, approvalID := range list {
		n.withdraw(ctx, v, approvalID)
	}
}

// withdraw removes the notification of an approval from every device of the session's member.
// Neither a viewing device nor a setting holds it back.
func (n *notices) withdraw(ctx context.Context, v Session, approvalID string) {
	devices, err := n.devices(ctx, v.MemberID)
	if err != nil {
		n.s.log.Warn("a push was not withdrawn", "session_id", v.ID, "error", err)
		return
	}
	for _, device := range devices {
		if err := n.s.cfg.Push.Withdraw(ctx, device, approvalID); err != nil {
			n.s.log.Warn("a push was not withdrawn", "session_id", v.ID, "error", err)
		}
	}
}

// devices returns the devices of a member that are not revoked.
func (n *notices) devices(ctx context.Context, memberID string) ([]string, error) {
	rows, err := n.s.cfg.DB.QueryContext(ctx,
		`SELECT id FROM devices WHERE member_id = ? AND revoked_at IS NULL ORDER BY id`, memberID)
	if err != nil {
		return nil, fmt.Errorf("session: read the devices: %w", err)
	}
	defer rows.Close()
	var list []string
	for rows.Next() {
		var deviceID string
		if err := rows.Scan(&deviceID); err != nil {
			return nil, fmt.Errorf("session: read a device: %w", err)
		}
		list = append(list, deviceID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session: read the devices: %w", err)
	}
	return list, nil
}

// clip returns at most n characters of text.
func clip(text string, n int) string {
	if r := []rune(text); len(r) > n {
		return string(r[:n])
	}
	return text
}
