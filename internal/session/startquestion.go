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

// watchStart looks at the first screens of an agent until ctx ends, and reports each question
// that the agent asks there, once. Its hooks do not run yet, so nothing else tells of it. The
// time is the real one: it only decides when the screen is read.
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
	// A question can still be on the screen shortly after its answer.
	seen := make(map[string]bool)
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
		q := r.adapter.StartQuestion(view.Rows(), v.Workdir)
		if q == nil || seen[q.Tool] {
			// Nothing is asked, or the screen has to change first: only output brings news.
			select {
			case b, ok := <-a.Output:
				if !ok {
					return
				}
				_, _ = view.Write(b)
			case <-ctx.Done():
				return
			}
			continue
		}
		seen[q.Tool] = true
		select {
		case asked <- q:
		case <-ctx.Done():
			return
		}
	}
}

// answerStart lets the member answer a question of an agent that has not started: from any
// device, as an approval, or in the agent's own terminal. It reports whether the agent still
// runs then, and the question that it asks next when that one came meanwhile.
func (s *Service) answerStart(r *run, q *agent.StartQuestion, asked <-chan *agent.StartQuestion) (next *agent.StartQuestion, ok bool) {
	ctx := context.WithoutCancel(r.ctx)
	if q.Accept == nil {
		s.log.Warn("an agent asks something unknown before it starts; its terminal has the question", "session_id", r.id)
		return nil, true
	}
	if q.Plain {
		s.acceptStart(ctx, r, q)
		return nil, true
	}
	v, err := s.Get(ctx, r.id)
	if err != nil {
		return nil, false
	}
	held, err := s.requested(ctx, v, r, "start", &agent.ApprovalRequest{Tool: q.Tool, Input: q.Input})
	if err != nil || held == nil {
		return nil, true // the terminal has it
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
		return nil, false
	}
	var got answer
	select {
	case got = <-answered:
	case <-r.started: // answered in the terminal
		s.cfg.Approvals.Withdraw(ctx, r.id, "answered in the terminal")
		got = <-answered
	case next = <-asked: // the same, and another question follows
		s.cfg.Approvals.Withdraw(ctx, r.id, "answered in the terminal")
		got = <-answered
	case <-r.ctx.Done():
		<-answered
		return nil, false
	}
	state := card.State
	if state == "" {
		state = approvalDeferred
	}
	unlock := s.lockLife(r.id)
	now, noted := s.noteResolved(ctx, r, card, state)
	if noted && now.State == StateAwaitingApproval {
		s.moveTo(ctx, r.id, StateWorking)
	}
	unlock()
	if !noted {
		return nil, false
	}
	switch {
	case next != nil: // the answer is for a screen that is gone
	case got.err == nil && got.decision.Behavior == decisionAllow && state == approvalAllowed:
		s.acceptStart(ctx, r, q)
	case got.err == nil && got.decision.Behavior == decisionDeny && state == approvalDenied:
		// The agent has nothing to do without a yes.
		s.spawn(func() { s.fail(r, q.Refused) })
		return nil, false
	}
	return next, true
}

// acceptStart answers yes to a question of an agent that has not started.
func (s *Service) acceptStart(ctx context.Context, r *run, q *agent.StartQuestion) {
	r.typing.Lock()
	err := s.walk(ctx, r, q.Accept)
	r.typing.Unlock()
	if err != nil {
		s.log.Warn("the answer to an agent's first question was not typed", "session_id", r.id, "error", err)
	}
}
