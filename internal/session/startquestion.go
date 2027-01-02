package session

import (
	"context"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/screen"
)

// startQuiet is how long the first screen of an agent has to stand still before it is read.
const startQuiet = 250 * time.Millisecond

const errNotTrusted = "You did not trust this folder, so the agent did not start."

// watchStart looks at the first screens of an agent until ctx ends, and reports a question
// that the agent asks there. Its hooks do not run yet, so nothing else tells of it. The time
// is the real one: it only decides when the screen is read.
func (s *Service) watchStart(ctx context.Context, r *run, asked chan<- *agent.StartQuestion) {
	s.runMu.Lock()
	terminalID := r.terminalID
	s.runMu.Unlock()
	if terminalID == "" {
		return
	}
	v, err := s.Get(ctx, r.id)
	if err != nil {
		return
	}
	a, err := s.cfg.Terminals.Attach(ctx, callerOf(r.memberID, r.projectID), terminalID,
		terminal.AttachRequest{Cols: termCols, Rows: termRows, Replay: true})
	if err != nil {
		return
	}
	defer a.Close()
	view := screen.New(termCols, termRows)
	_, _ = view.Write(a.Replay)
	for {
		quiet := time.NewTimer(startQuiet)
		select {
		case b, ok := <-a.Output:
			quiet.Stop()
			if !ok {
				return
			}
			_, _ = view.Write(b)
			continue
		case <-ctx.Done():
			quiet.Stop()
			return
		case <-quiet.C:
		}
		if q := r.adapter.StartQuestion(view.Rows(), v.Workdir); q != nil {
			asked <- q
			return
		}
	}
}

// answerStart lets the member answer the question of an agent that has not started: from any
// device, as an approval, or in the agent's own terminal. It reports whether the agent has
// started then.
func (s *Service) answerStart(r *run, q *agent.StartQuestion) bool {
	if q.Accept == nil {
		s.log.Warn("an agent asks something unknown before it starts; its terminal has the question", "session_id", r.id)
		return s.startedInTerminal(r)
	}
	ctx := context.WithoutCancel(r.ctx)
	v, err := s.Get(ctx, r.id)
	if err != nil {
		return false
	}
	held, err := s.requested(ctx, v, r, "start", &agent.ApprovalRequest{Tool: q.Tool, Input: q.Input})
	if err != nil || held == nil {
		return s.startedInTerminal(r)
	}
	type answer struct {
		decision agent.Decision
		err      error
	}
	answered := make(chan answer, 1)
	card := &held.card
	if !s.spawn(func() {
		d, err := s.cfg.Approvals.Ask(WithApprovalCard(r.ctx, card), held.session, held.req)
		answered <- answer{d, err}
	}) {
		return false
	}
	var got answer
	select {
	case got = <-answered:
	case <-r.started: // answered in the terminal
		s.cfg.Approvals.Withdraw(ctx, r.id, "answered in the terminal")
		got = <-answered
	case <-r.ctx.Done():
		<-answered
		return false
	}
	state := card.State
	if state == "" {
		state = approvalDeferred
	}
	unlock := s.lockLife(r.id)
	now, ok := s.noteResolved(ctx, r, card, state)
	if ok && now.State == StateAwaitingApproval {
		s.moveTo(ctx, r.id, StateWorking)
	}
	unlock()
	if !ok {
		return false
	}
	switch {
	case got.err == nil && got.decision.Behavior == decisionAllow && state == approvalAllowed:
		r.typing.Lock()
		err := s.walk(ctx, r, q.Accept)
		r.typing.Unlock()
		if err != nil {
			s.log.Warn("the answer to an agent's first question was not typed", "session_id", r.id, "error", err)
		}
	case got.err == nil && got.decision.Behavior == decisionDeny && state == approvalDenied:
		// The agent has nothing to do without a yes.
		s.spawn(func() { s.fail(r, errNotTrusted) })
		return false
	}
	return s.startedInTerminal(r)
}

// startedInTerminal waits until the agent starts, however long its question stands open.
func (s *Service) startedInTerminal(r *run) bool {
	select {
	case <-r.started:
		return r.ctx.Err() == nil
	case <-r.ctx.Done():
		return false
	}
}
