// The intake of the hook calls of the agents. The events of one session are handled one at
// a time, in the order they arrive: each is masked, then stored and sent, or only sent, and
// then moves the session's state. A permission request is stored as a card, held by the
// approval service while the session's other events go on, and resolved with a second card.
// An event of a session that is over, or of an agent process that has since been replaced,
// is dropped. Nothing here logs a payload.
package session

import (
	"context"
	"encoding/json"
	"slices"
	"sync"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/hook"
)

var _ hook.Handler = (*Service)(nil)

// hookQueueMax is how many calls of one session may wait, the one being handled included,
// before an assistant_delta is dropped.
const hookQueueMax = 1000

const kindDelta = "assistant_delta"

// The values of agent.Decision.Behavior.
const (
	decisionAllow    = "allow"
	decisionDeny     = "deny"
	decisionTerminal = "terminal"
)

// The values of ApprovalCard.State.
const (
	approvalAllowed  = "allowed"
	approvalDenied   = "denied"
	approvalDeferred = "deferred"
	approvalExpired  = "expired"
)

// ApprovalCard links one Ask to its cards in the event stream.
type ApprovalCard struct {
	ID  string // the approval's id, a ULID; Ask uses it as the row's id
	Seq int64  // the number of the approval_requested event; the row's seq

	// Ask sets these before it returns.
	State    string // allowed, denied, deferred or expired
	ByDevice string // the name of the deciding device; "" when no device decided
}

type approvalCardKey struct{}

// WithApprovalCard returns a context that carries c to Ask.
func WithApprovalCard(ctx context.Context, c *ApprovalCard) context.Context {
	return context.WithValue(ctx, approvalCardKey{}, c)
}

// ApprovalCardFrom returns the card ctx carries, or nil when there is none.
func ApprovalCardFrom(ctx context.Context) *ApprovalCard {
	c, _ := ctx.Value(approvalCardKey{}).(*ApprovalCard)
	return c
}

type hookQueueKey struct {
	s         *Service
	sessionID string
}

// hookQueues holds the turns of the hook calls of each session, the one being handled
// first. A session has an entry only while a call of it is being handled.
var hookQueues = struct {
	sync.Mutex
	turns map[hookQueueKey][]chan struct{}
}{turns: map[hookQueueKey][]chan struct{}{}}

// takeTurn waits until every earlier call of the session is done, and returns the function
// that gives the turn to the next one.
func (s *Service) takeTurn(sessionID string) (done func()) {
	key := hookQueueKey{s, sessionID}
	turn := make(chan struct{})
	hookQueues.Lock()
	first := len(hookQueues.turns[key]) == 0
	hookQueues.turns[key] = append(hookQueues.turns[key], turn)
	hookQueues.Unlock()
	if !first {
		<-turn
	}
	return func() {
		hookQueues.Lock()
		defer hookQueues.Unlock()
		rest := hookQueues.turns[key][1:]
		if len(rest) == 0 {
			delete(hookQueues.turns, key)
			return
		}
		hookQueues.turns[key] = rest
		close(rest[0])
	}
}

func (s *Service) queuedHooks(sessionID string) int {
	hookQueues.Lock()
	defer hookQueues.Unlock()
	return len(hookQueues.turns[hookQueueKey{s, sessionID}])
}

func emptyHookReply() []byte { return []byte("{}") }

// Hook implements hook.Handler. Every call gets the empty reply, except a permission
// request that was decided: it waits for the decision and gets it as the agent reads it. With
// the empty reply the agent asks in its terminal. ctx ends when the hook client leaves.
func (s *Service) Hook(ctx context.Context, sessionID string, ev agent.HookEvent) ([]byte, error) {
	// Before any wait, because the start of a session waits for it.
	if ev.Name == "SessionStart" {
		s.agentStarted(sessionID)
	}
	if !s.cfg.Features.On(feature.Sessions) {
		return emptyHookReply(), nil
	}
	// The process that reports, which may be replaced while the call waits.
	r := s.currentRun(sessionID)
	// What the agent reported is kept, even when its hook command has given up.
	kept := context.WithoutCancel(ctx)
	if s.queuedHooks(sessionID) >= hookQueueMax && s.onlyDeltas(kept, sessionID, ev) {
		return emptyHookReply(), nil
	}
	held, err := s.inTurn(context.WithValue(kept, hookClientKey{}, ctx), sessionID, r, ev)
	if err != nil {
		return nil, err
	}
	if held == nil {
		return emptyHookReply(), nil
	}
	// The turn is given up: the session's other events go on while a person decides.
	defer held.done()
	return s.decide(held.ctx, r, held), nil
}

func (s *Service) inTurn(ctx context.Context, sessionID string, r *run, ev agent.HookEvent) (*heldRequest, error) {
	done := s.takeTurn(sessionID)
	defer done()
	return s.intake(ctx, sessionID, r, ev)
}

// normalize reads a hook call with the adapter of the session's agent. A call that cannot be
// read gives nothing.
func (s *Service) normalize(v Session, ev agent.HookEvent) ([]agent.Event, *agent.ApprovalRequest) {
	adapter, ok := s.cfg.Agents(v.Agent)
	if !ok {
		s.log.Warn("a hook event has no adapter", "event", ev.Name)
		return nil, nil
	}
	events, req, err := adapter.Normalize(ev)
	if err != nil {
		// The name only: the error may quote the event.
		s.log.Warn("a hook event was not understood", "event", ev.Name)
		return nil, nil
	}
	return events, req
}

func (s *Service) onlyDeltas(ctx context.Context, sessionID string, ev agent.HookEvent) bool {
	v, err := s.Get(ctx, sessionID)
	if err != nil {
		return false
	}
	events, req := s.normalize(v, ev)
	return req == nil && len(events) > 0 &&
		!slices.ContainsFunc(events, func(e agent.Event) bool { return e.Kind != kindDelta })
}

// incoming is one event that is ready to be stored: masked, and for a prompt that was typed
// here, with what it was typed with.
type incoming struct {
	agent.Event
	typed *sentText
}

// hookClientKey holds the context that ends when the hook client leaves.
type hookClientKey struct{}

// intake handles one hook call of the process r. It returns the permission request that now
// waits for a decision, or nil. The caller has the session's turn.
func (s *Service) intake(ctx context.Context, sessionID string, r *run, ev agent.HookEvent) (*heldRequest, error) {
	v, err := s.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	events, req := s.normalize(v, ev)
	if req != nil {
		return s.requested(ctx, v, r, ev.Name, req)
	}
	if r != nil {
		events = r.messages.messagesOf(events)
		for _, e := range events {
			r.tools.follow(e)
		}
	}
	if len(events) == 0 {
		return nil, nil
	}
	// Masked before the life lock is taken, because it may take a while.
	batch := make([]incoming, len(events))
	for i, e := range events {
		in := incoming{Event: e}
		if e.Kind == "user_prompt" {
			in.Payload, in.typed = s.asTyped(sessionID, e)
		}
		in.Payload = s.cfg.Masker.Mask(ctx, v.ProjectID, v.MemberID, s.hideToken(ctx, r, in.Payload))
		batch[i] = in
	}

	// Held so that the session cannot end between the check and the last event.
	unlock := s.lockLife(sessionID)
	defer func() { unlock() }()
	if v, err = s.Get(ctx, sessionID); err != nil {
		return nil, err
	}
	if s.finished(v, r) {
		s.log.Debug("a hook event of a finished agent was dropped", "session_id", sessionID, "event", ev.Name)
		return nil, nil
	}
	var prompts []int64
	for _, in := range batch {
		// Before the state moves, so that the session never looks idle in between.
		if r != nil && in.Background != nil {
			s.reportBackground(r, *in.Background)
		}
		s.followMode(ctx, sessionID, in.PermissionMode)
		if seq := s.take(ctx, sessionID, in); seq > 0 {
			prompts = append(prompts, seq)
		}
	}
	unlock()
	unlock = func() {}
	// The agent waits for the reply to this call, so the files are still those before the turn.
	for _, seq := range prompts {
		s.snapshotPrompt(ctx, v, seq)
	}
	return nil, nil
}

// finished says whether a call of the process r comes too late: the session is over, or
// another process has taken it over. The caller holds the life lock.
func (s *Service) finished(v Session, r *run) bool {
	cur := s.currentRun(v.ID)
	return over(v.State) || cur != nil && cur != r
}

// heldRequest is a permission request whose first card is stored.
type heldRequest struct {
	session Session
	adapter agent.AgentAdapter
	req     agent.ApprovalRequest // unmasked, as the agent asked it
	card    ApprovalCard
	// ctx ends when the hook client leaves, or when the request is answered in the terminal.
	ctx  context.Context
	done context.CancelFunc
}

type suggestionCard struct {
	Label string `json:"label"`
	Index int    `json:"index"`
}

// requested stores the approval_requested card of req and moves the session to
// awaiting_approval. It returns nil when nothing is to be asked. The caller has the
// session's turn.
func (s *Service) requested(ctx context.Context, v Session, r *run, event string, req *agent.ApprovalRequest) (*heldRequest, error) {
	adapter, ok := s.cfg.Agents(v.Agent)
	if !ok || s.cfg.Approvals == nil {
		return nil, nil
	}
	held := &heldRequest{adapter: adapter, req: *req, card: ApprovalCard{ID: s.cfg.IDs.ULID()}}
	client, ok := ctx.Value(hookClientKey{}).(context.Context)
	if !ok {
		client = ctx
	}
	suggestions := []suggestionCard{}
	for _, g := range req.Suggestions {
		suggestions = append(suggestions, suggestionCard{g.Label, g.Index})
	}
	payload, err := json.Marshal(map[string]any{
		"approval_id": held.card.ID, "session_id": v.ID, "tool": req.Tool, "input": req.Input,
		"suggestions": suggestions, "cwd": v.Workdir,
	})
	if err != nil {
		s.log.Warn("a permission request could not be encoded", "session_id", v.ID, "event", event)
		return nil, nil
	}
	payload = s.cfg.Masker.Mask(ctx, v.ProjectID, v.MemberID, s.hideToken(ctx, r, payload))

	sessionID := v.ID
	unlock := s.lockLife(sessionID)
	defer unlock()
	if v, err = s.Get(ctx, sessionID); err != nil {
		return nil, err
	}
	if s.finished(v, r) {
		s.log.Debug("a hook event of a finished agent was dropped", "session_id", sessionID, "event", event)
		return nil, nil
	}
	held.card.Seq, err = s.Append(ctx, sessionID, agent.Event{Kind: "approval_requested", Payload: payload, Question: len(req.Questions) > 0})
	if err != nil {
		s.log.Warn("an event was not recorded", "session_id", sessionID, "kind", "approval_requested", "error", err)
		return nil, nil
	}
	// The table of states reaches awaiting_approval from working only.
	if v.State == StateStarting || v.State == StateAwaitingInput {
		s.moveTo(ctx, sessionID, StateWorking)
	}
	s.moveTo(ctx, sessionID, StateAwaitingApproval)
	if held.session, err = s.Get(ctx, sessionID); err != nil {
		return nil, err
	}
	// Still in the session's turn, so that the end of the call cannot be missed.
	if r != nil {
		held.ctx, held.done = r.tools.waiting(client, *req)
	} else {
		held.ctx, held.done = context.WithCancel(client)
	}
	return held, nil
}

// decide asks for the decision on a held request, stores the approval_resolved card and
// returns the reply to the hook. ctx is the one of the hook call, so that Ask sees its client
// leave. Only a decision that is stored as allowed allows.
func (s *Service) decide(ctx context.Context, r *run, held *heldRequest) []byte {
	id := held.session.ID
	card := &held.card
	// The approval service stores the input and masks what the shared masker knows, which the
	// hook token is not. The reply below is still made from the request as the agent asked it.
	asked := held.req
	asked.Input = s.hideToken(ctx, r, asked.Input)
	decision, err := s.cfg.Approvals.Ask(WithApprovalCard(ctx, card), held.session, asked)
	if err != nil {
		s.log.Warn("a permission request was left to the terminal", "session_id", id, "error", err)
	}
	if err != nil ||
		decision.Behavior == decisionAllow && card.State != approvalAllowed ||
		decision.Behavior == decisionDeny && card.State != approvalDenied {
		decision = agent.Decision{Behavior: decisionTerminal}
	}
	state := card.State
	if !slices.Contains([]string{approvalAllowed, approvalDenied, approvalDeferred, approvalExpired}, state) {
		state = approvalDeferred
	}
	reply, encodeErr := held.adapter.EncodeDecision(decision, held.req)

	ctx = context.WithoutCancel(ctx)
	unlock := s.lockLife(id)
	defer unlock()
	v, ok := s.noteResolved(ctx, r, card, state)
	if !ok {
		return emptyHookReply()
	}
	if encodeErr != nil {
		// The session keeps waiting, for the answer in the terminal.
		s.log.Warn("a decision could not be encoded", "session_id", id)
		return emptyHookReply()
	}
	// A session that was moved on meanwhile, by an interrupt for one, is left there.
	switch {
	case decision.Behavior == decisionDeny && decision.Interrupt:
		if v.State == StateWorking || v.State == StateAwaitingApproval {
			s.moveTo(ctx, id, StateAwaitingInput)
		}
	case v.State == StateAwaitingApproval:
		s.moveTo(ctx, id, StateWorking)
	}
	return reply
}

// noteResolved stores the approval_resolved card. ok is false when the session is over, or
// when the card could not be stored. The caller holds the life lock.
func (s *Service) noteResolved(ctx context.Context, r *run, card *ApprovalCard, state string) (v Session, ok bool) {
	id := r.id
	v, err := s.Get(ctx, id)
	if err != nil {
		s.log.Warn("a decision was not recorded", "session_id", id, "error", err)
		return v, false
	}
	if s.finished(v, r) {
		return v, false
	}
	var device any
	if card.ByDevice != "" {
		device = card.ByDevice
	}
	payload, err := json.Marshal(map[string]any{"approval_id": card.ID, "state": state, "by_device": device})
	if err == nil {
		payload = s.cfg.Masker.Mask(ctx, v.ProjectID, v.MemberID, payload)
		_, err = s.Append(ctx, id, agent.Event{Kind: "approval_resolved", Payload: payload})
	}
	if err != nil {
		s.log.Warn("an event was not recorded", "session_id", id, "kind", "approval_resolved", "error", err)
		return v, false
	}
	return v, true
}

func (s *Service) moveTo(ctx context.Context, sessionID string, to State) {
	if err := s.SetState(ctx, sessionID, to, ""); err != nil {
		s.log.Warn("a session was not moved", "session_id", sessionID, "to", string(to), "error", err)
	}
}

// take stores and sends one event, or only sends it, and moves the session's state. For a
// prompt it returns the number of its event, else 0. The caller holds the life lock.
func (s *Service) take(ctx context.Context, sessionID string, in incoming) (prompt int64) {
	var err error
	switch in.Kind {
	case kindDelta:
		err = s.Send(ctx, sessionID, in.Event)
	case "user_prompt":
		if in.typed != nil && in.typed.late > 0 {
			// Its event is there already, as one that the agent had not confirmed.
			prompt = in.typed.late
			payload, _ := json.Marshal(map[string]int64{"prompt_seq": prompt})
			_, err = s.Append(ctx, sessionID, agent.Event{Kind: kindConfirmed, Payload: payload})
			s.runMu.Lock()
			in.typed.confirmed = true
			s.runMu.Unlock()
			break
		}
		// The waiting Prompt is told here: masking may have changed the text it compares.
		if prompt, err = s.Append(context.WithValue(ctx, ownEvent{}, true), sessionID, in.Event); err == nil {
			s.reported(in.typed, prompt)
		}
	default:
		_, err = s.Append(ctx, sessionID, in.Event)
	}
	if err != nil {
		s.log.Warn("an event was not recorded", "session_id", sessionID, "kind", in.Kind, "error", err)
		return 0
	}
	var to State
	switch in.Kind {
	case "user_prompt", "tool_started":
		to = StateWorking
	case "turn_finished", "turn_failed", "needs_input":
		to = StateAwaitingInput
	default:
		return prompt
	}
	// A prompt that the agent queues, or another call beside it, does not answer a question that
	// waits: the session still needs its member. What does answer it was followed before.
	if r := s.currentRun(sessionID); r != nil && r.tools.asks() {
		return prompt
	}
	s.moveTo(ctx, sessionID, to)
	return prompt
}

// asTyped gives a reported prompt the text and device it was typed with here. A prompt that
// was typed in the terminal is returned unchanged, with nil.
func (s *Service) asTyped(sessionID string, ev agent.Event) (json.RawMessage, *sentText) {
	var fields map[string]any
	if json.Unmarshal(ev.Payload, &fields) != nil {
		return ev.Payload, nil
	}
	text, _ := fields["text"].(string)
	p := s.sentFor(sessionID, text)
	if p == nil && ev.Pictures > 0 {
		p = s.unconfirmedWith(sessionID, func(p *sentText) bool { return p.pictured(ev.Bare, ev.Pictures) })
	}
	if p == nil {
		return ev.Payload, nil
	}
	device := fields["by_device"]
	p.fill(fields)
	if fields["text"] = p.text; p.byDevice == "" {
		fields["by_device"] = device
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return ev.Payload, nil
	}
	return b, p
}

// sentFor is the typed prompt that the agent now reports as reported, or nil.
func (s *Service) sentFor(sessionID, reported string) *sentText {
	return s.unconfirmed(sessionID, reported)
}

// reported hands the number of a typed prompt's event to whoever waits for it.
func (s *Service) reported(p *sentText, seq int64) {
	if p == nil {
		return
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if p.waiting {
		p.waiting, p.confirmed = false, true
		p.seq <- seq
	}
}
