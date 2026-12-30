package session

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

const intakeSecret = "intake-test-value-1234"

// intakeCall is the raw event of the stub agent: the events it stands for.
type intakeCall struct {
	Events   []intakeEvent `json:"events,omitempty"`
	Approval bool          `json:"approval,omitempty"`
	Secret   string        `json:"secret,omitempty"` // put into the approval's input and label
	Broken   string        `json:"broken,omitempty"`
}

const intakeRaw = "intake-raw-suggestion"

var errIntakeEncode = errors.New("stub: cannot encode")

// EncodeDecision makes the stub agent's reply: the behavior. A message of "unencodable"
// cannot be encoded.
func (a *runAdapter) EncodeDecision(d agent.Decision, _ agent.ApprovalRequest) ([]byte, error) {
	if d.Message == "unencodable" {
		return nil, errIntakeEncode
	}
	if d.Behavior == decisionTerminal {
		return []byte("{}"), nil
	}
	return []byte(`{"behavior":"` + d.Behavior + `"}`), nil
}

type intakeEvent struct {
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// Normalize makes the stub agent's adapter read an intakeCall.
func (a *runAdapter) Normalize(raw agent.HookEvent) ([]agent.Event, *agent.ApprovalRequest, error) {
	if len(raw.Raw) == 0 {
		return nil, nil, nil
	}
	var call intakeCall
	if err := json.Unmarshal(raw.Raw, &call); err != nil {
		return nil, nil, err
	}
	if call.Broken != "" {
		return nil, nil, errors.New("stub: cannot read " + call.Broken)
	}
	if call.Approval {
		input, err := json.Marshal(map[string]string{"command": "ls " + call.Secret})
		if err != nil {
			return nil, nil, err
		}
		return nil, &agent.ApprovalRequest{Tool: "Bash", Input: input, Suggestions: []agent.Suggestion{
			{Label: "Always allow: ls " + call.Secret, Index: 1, Raw: json.RawMessage(`{"rule":"` + intakeRaw + `"}`)},
		}}, nil
	}
	var out []agent.Event
	for _, e := range call.Events {
		out = append(out, agent.Event{Kind: e.Kind, Payload: e.Payload})
	}
	return out, nil, nil
}

func intakeHook(name string, call intakeCall) agent.HookEvent {
	raw, err := json.Marshal(call)
	if err != nil {
		panic(err)
	}
	return agent.HookEvent{Name: name, Raw: raw}
}

func oneEvent(kind, payload string) agent.HookEvent {
	return intakeHook("Stub", intakeCall{Events: []intakeEvent{{kind, json.RawMessage(payload)}}})
}

func promptEvent(text string) agent.HookEvent {
	b, err := json.Marshal(map[string]any{"text": text, "attachments": []string{}, "by_device": nil, "queued": false})
	if err != nil {
		panic(err)
	}
	return oneEvent("user_prompt", string(b))
}

// settled is an idle session whose start signal has been handled, so that no call of the
// stub agent is still on its way into the session's queue.
func (h *runHarness) settled(name string) Session {
	h.t.Helper()
	v := h.idle(name)
	h.stubs.Wait()
	return v
}

func (h *runHarness) hook(id string, ev agent.HookEvent) {
	h.t.Helper()
	out, err := h.s.Hook(context.Background(), id, ev)
	if err != nil || string(out) != "{}" {
		h.t.Fatalf("Hook = %s, %v", out, err)
	}
}

// hookLater makes a call on its own goroutine and returns once it waits behind n-1 others.
func (h *runHarness) hookLater(wg *sync.WaitGroup, id string, n int, ev agent.HookEvent) {
	h.t.Helper()
	wg.Add(1)
	go func() {
		defer wg.Done()
		if out, err := h.s.Hook(context.Background(), id, ev); err != nil || string(out) != "{}" {
			h.t.Errorf("Hook = %s, %v", out, err)
		}
	}()
	h.until("the call to wait", func() bool { return h.s.queuedHooks(id) >= n })
}

func (h *runHarness) sent() []storeSent { return h.s.cfg.Notifier.(*storeNotifier).all() }

func (h *runHarness) sentKinds(id string) []string {
	var out []string
	for _, s := range h.sent() {
		if s.event == "session.event" && s.e.SessionID == id {
			out = append(out, s.e.Kind)
		}
	}
	return out
}

func TestF14_eventsOfOneSessionKeepTheirOrder(t *testing.T) {
	h := newRunHarness(t)
	v, other := h.settled("ordered"), h.settled("other")
	done := h.s.takeTurn(v.ID)
	var wg sync.WaitGroup
	for i := range 50 {
		h.hookLater(&wg, v.ID, i+2, oneEvent("assistant_message", `{"text":"`+strconv.Itoa(i)+`"}`))
	}
	// Another session is not held up by the one that waits.
	h.hook(other.ID, oneEvent("assistant_message", `{"text":"other"}`))
	if len(h.events(other.ID, "assistant_message")) != 1 || len(h.events(v.ID, "assistant_message")) != 0 {
		t.Fatal("the sessions are not handled apart")
	}
	done()
	wg.Wait()
	list := h.events(v.ID, "assistant_message")
	if len(list) != 50 {
		t.Fatalf("%d events", len(list))
	}
	for i, e := range list {
		if string(e.Payload) != `{"text":"`+strconv.Itoa(i)+`"}` {
			t.Fatalf("event %d is out of order", i)
		}
	}
}

func TestF14_fullQueueDropsOnlyDeltas(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("full")
	done := h.s.takeTurn(v.ID)
	var wg sync.WaitGroup
	for i := range hookQueueMax - 1 {
		h.hookLater(&wg, v.ID, i+2, agent.HookEvent{Name: "Stub"})
	}
	// Returns although the session's turn is taken.
	h.hook(v.ID, oneEvent(kindDelta, `{"message_id":"m","index":0,"final":false,"text":"x"}`))
	h.hookLater(&wg, v.ID, hookQueueMax+1, oneEvent("assistant_message", `{"text":"kept"}`))
	done()
	wg.Wait()
	if slices.Contains(h.sentKinds(v.ID), kindDelta) {
		t.Error("a delta beyond the queue was sent")
	}
	if len(h.events(v.ID, "assistant_message")) != 1 {
		t.Error("another event beyond the queue was lost")
	}
}

func TestF14_eachKindIsStoredAndMovesTheState(t *testing.T) {
	h := newRunHarness(t)
	v := h.idle("kinds")
	for _, c := range []struct {
		kind string
		want State
	}{
		{"session_started", StateAwaitingInput},
		{"user_prompt", StateWorking},
		{"assistant_message", StateWorking},
		{"turn_finished", StateAwaitingInput},
		{"tool_started", StateWorking},
		{"tool_finished", StateWorking},
		{"tool_failed", StateWorking},
		{"subagent_started", StateWorking},
		{"subagent_finished", StateWorking},
		{"compacted", StateWorking},
		{"cwd_changed", StateWorking},
		{"turn_failed", StateAwaitingInput},
		{"tool_started", StateWorking},
		{"needs_input", StateAwaitingInput},
		{"turn_finished", StateAwaitingInput},
	} {
		before := len(h.events(v.ID, c.kind))
		payload := `{}`
		if c.kind == kindMessage {
			payload = `{"text":"done"}`
		}
		h.hook(v.ID, oneEvent(c.kind, payload))
		if len(h.events(v.ID, c.kind)) != before+1 {
			t.Errorf("%s was not stored", c.kind)
		}
		if got := h.get(v.ID).State; got != c.want {
			t.Errorf("after %s the state is %s, want %s", c.kind, got, c.want)
		}
	}
}

func TestF14_deltaIsSentAndNotStored(t *testing.T) {
	h := newRunHarness(t)
	v := h.idle("delta")
	h.hook(v.ID, oneEvent(kindDelta, `{"message_id":"m","index":0,"final":false,"text":"x"}`))
	if len(h.events(v.ID, kindDelta)) != 0 || !slices.Contains(h.sentKinds(v.ID), kindDelta) {
		t.Error("want a delta that is sent and not stored")
	}
}

func TestF14_finishedEditTouchesTheWatcher(t *testing.T) {
	h := newRunHarness(t)
	var mu sync.Mutex
	var touched []string
	h.s.TouchOnEdit(func(id string) {
		mu.Lock()
		defer mu.Unlock()
		touched = append(touched, id)
	})
	v := h.idle("edit")
	h.hook(v.ID, oneEvent("tool_finished", `{}`))
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(touched, []string{v.ID}) {
		t.Errorf("touched %d times", len(touched))
	}
}

func TestF14_2_promptThroughRPCAndTerminal(t *testing.T) {
	h := newRunHarness(t)
	v := h.idle("prompts")
	type result struct {
		seq int64
		err error
	}
	got := make(chan result, 1)
	go func() {
		seq, err := h.s.Prompt(context.Background(), v.ID, "from the app", "Asha's phone")
		got <- result{seq, err}
	}()
	h.until("the typed prompt", func() bool { return h.s.sentFor(v.ID, "from the app") != nil })
	h.hook(v.ID, promptEvent("from the app"))
	first := <-got
	if first.err != nil {
		t.Fatal(first.err)
	}
	h.hook(v.ID, promptEvent("from the terminal"))

	list := h.events(v.ID, "user_prompt")
	if len(list) != 2 || list[0].Seq != first.seq {
		t.Fatalf("%d user_prompt events", len(list))
	}
	for i, want := range []string{`"by_device":"Asha's phone"`, `"by_device":null`} {
		if !strings.Contains(string(list[i].Payload), want) {
			t.Errorf("event %d has the wrong device", i)
		}
	}
}

func intakeMasker() func(*Config) {
	m := redact.New()
	m.SetSource("test", func(context.Context, string, string) []string { return []string{intakeSecret} })
	return func(c *Config) { c.Masker = m }
}

func TestF14_maskedBeforeItIsStoredOrSent(t *testing.T) {
	h := newRunHarness(t, intakeMasker())
	v := h.idle("masked")
	h.hook(v.ID, oneEvent("tool_started", `{"input":{"command":"echo `+intakeSecret+`"}}`))
	h.hook(v.ID, oneEvent(kindDelta, `{"message_id":"m","index":0,"final":false,"text":"`+intakeSecret+`"}`))

	var rows string
	if err := h.s.cfg.DB.QueryRow(`SELECT group_concat(payload) FROM session_events WHERE session_id = ?`, v.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rows, intakeSecret) || !strings.Contains(rows, "echo ") {
		t.Error("the row holds the value, or lost the rest of the event")
	}
	for _, s := range h.sent() {
		if strings.Contains(string(s.e.Payload), intakeSecret) {
			t.Error("a sent event holds the value")
		}
	}
	if len(h.sentKinds(v.ID)) != 2 {
		t.Error("want both events sent")
	}
}

// TestF14_theHookTokenIsMasked: a tool of the agent can print the token, which no source of
// the shared masker knows. A resumed session has a new one.
func TestF14_theHookTokenIsMasked(t *testing.T) {
	approvals := &intakeApprovals{}
	h := newRunHarness(t, approvals.use)
	ctx := context.Background()
	v := h.settled("token")
	var input string
	approvals.answer = func(_ context.Context, card *ApprovalCard, req agent.ApprovalRequest) (agent.Decision, error) {
		input = string(req.Input)
		card.State = approvalAllowed
		return agent.Decision{Behavior: decisionAllow}, nil
	}
	var tokens []string
	report := func() {
		t.Helper()
		_, spec := h.process(v.ID)
		got := runTokens(spec.Env)
		if len(got) != 1 {
			t.Fatalf("the token variable is there %d times", len(got))
		}
		tokens = append(tokens, got[0])
		h.hook(v.ID, oneEvent("tool_finished", `{"output":"printed `+got[0]+`"}`))
		h.hook(v.ID, oneEvent(kindDelta, `{"message_id":"m","index":0,"final":false,"text":"`+got[0]+`"}`))
		if reply := h.permission(ctx, v.ID, got[0]); reply != `{"behavior":"allow"}` {
			t.Error("the request was not allowed")
		}
		if strings.Contains(input, got[0]) || !strings.Contains(input, "ls ") {
			t.Error("the approval's input holds the token, or lost the rest of the command")
		}
	}
	report()
	if _, err := h.s.End(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.s.Resume(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	report()
	if tokens[0] == tokens[1] {
		t.Fatal("the resumed session has the old token")
	}

	list := h.events(v.ID, "tool_finished")
	if len(list) != 2 {
		t.Fatalf("%d tool_finished events, want 2", len(list))
	}
	for _, e := range list {
		if !strings.Contains(string(e.Payload), "printed ") {
			t.Error("the event lost the rest of the output")
		}
	}
	var rows string
	if err := h.s.cfg.DB.QueryRow(`SELECT group_concat(payload) FROM session_events WHERE session_id = ?`, v.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	for _, token := range tokens {
		if strings.Contains(rows, token) {
			t.Error("a stored event holds a token")
		}
		for _, s := range h.sent() {
			if strings.Contains(string(s.e.Payload), token) {
				t.Error("a sent event holds a token")
			}
		}
	}
}

func TestF14_2_promptWithAMaskedValueIsOneEvent(t *testing.T) {
	h := newRunHarness(t, intakeMasker())
	v := h.idle("masked prompt")
	text := "use " + intakeSecret
	got := make(chan error, 1)
	go func() {
		_, err := h.s.Prompt(context.Background(), v.ID, text, "Asha's phone")
		got <- err
	}()
	h.until("the typed prompt", func() bool { return h.s.sentFor(v.ID, text) != nil })
	h.hook(v.ID, promptEvent(text))
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	list := h.events(v.ID, "user_prompt")
	if len(list) != 1 || strings.Contains(string(list[0].Payload), intakeSecret) {
		t.Fatal("want one masked event")
	}
}

func TestF14_4_aReportedPromptHoldsTheAttachmentIdsAndNoPath(t *testing.T) {
	for _, c := range []struct {
		name, text string
		attached   bool
	}{
		{"text and attachment", "look", true},
		{"attachment without text", "", true},
		{"text only", "just words", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newAttachHarness(t)
			h.reports = false
			v := h.ownSession(storeProject, "reported attachment")
			h.stubs.Wait()
			ids := []string{}
			if c.attached {
				ids = append(ids, h.attach(v.ID, "a.png", "bytes"))
			}
			type result struct {
				seq int64
				err error
			}
			got := make(chan result, 1)
			go func() {
				seq, err := h.s.promptWith(context.Background(), v.ID, promptSpec{text: c.text, byDevice: "Own phone", attachments: ids})
				got <- result{seq, err}
			}()
			h.until("the typed prompt", func() bool { return strings.HasSuffix(h.typed(v.ID), "\r") })
			// The agent reports all that was typed: the text and the path.
			full := strings.TrimSuffix(h.typed(v.ID), "\r")
			if strings.Contains(full, "a.png") != c.attached {
				t.Fatal("the typed text does not hold the path as expected")
			}
			h.hook(v.ID, promptEvent(full))
			done := <-got
			if done.err != nil {
				t.Fatal(done.err)
			}

			list := h.events(v.ID, "user_prompt")
			if len(list) != 1 || list[0].Seq != done.seq {
				t.Fatalf("%d user_prompt events, or not the prompt's number", len(list))
			}
			event := decodeInto[attachedEvent](t, list[0].Payload)
			if event.Text != c.text || event.Attachments == nil || !slices.Equal(event.Attachments, ids) {
				t.Error("the card does not hold the own text and the ids")
			}
			p := string(list[0].Payload)
			if strings.Contains(p, "a.png") {
				t.Error("the card holds a path")
			}
			if !strings.Contains(p, `"by_device":"Own phone"`) {
				t.Error("the card lost the device")
			}
		})
	}
}

func TestF14_badInputIsLoggedByNameOnly(t *testing.T) {
	h := newRunHarness(t)
	v := h.idle("bad")
	before := h.get(v.ID).LastSeq
	h.hook(v.ID, intakeHook("BrokenStub", intakeCall{Broken: intakeSecret}))
	if h.get(v.ID).LastSeq != before {
		t.Error("an unreadable event was stored")
	}
	log := h.log.String()
	if !strings.Contains(log, "BrokenStub") || strings.Contains(log, intakeSecret) {
		t.Error("want the event name in the log and nothing of the event")
	}
}

// lateCalls are the calls that must leave a finished session as it is.
func lateCalls() []agent.HookEvent {
	return []agent.HookEvent{
		oneEvent("assistant_message", `{"text":"late"}`),
		oneEvent("tool_finished", `{}`),
		oneEvent(kindDelta, `{"message_id":"m","index":0,"final":false,"text":"x"}`),
		promptEvent("late"),
		intakeHook("PermissionRequest", intakeCall{Approval: true}),
	}
}

func TestF14_aFinishedSessionTakesNoEvent(t *testing.T) {
	for _, want := range []State{StateEnded, StateFailed} {
		t.Run(string(want), func(t *testing.T) {
			approvals := &intakeApprovals{}
			h := newRunHarness(t, approvals.use)
			v := h.idle("over")
			if want == StateEnded {
				if _, err := h.s.End(context.Background(), v.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				proc, _ := h.process(v.ID)
				proc.Exit(9)
			}
			before := h.waitState(v.ID, want)
			// Events only: session.updated of the end may still be on its way.
			sent := len(h.sentKinds(v.ID))
			for _, ev := range lateCalls() {
				h.hook(v.ID, ev)
			}
			after := h.get(v.ID)
			if after.State != want || after.LastSeq != before.LastSeq || len(h.sentKinds(v.ID)) != sent {
				t.Error("a late call stored, sent or moved something")
			}
			if ended := h.events(v.ID, "session_ended"); len(ended) != 1 || ended[0].Seq != after.LastSeq {
				t.Error("session_ended is not the last event")
			}
			if approvals.count() != 0 {
				t.Error("a finished session asked for an approval")
			}
		})
	}
}

func TestF14_aWaitingEventIsDroppedWhenTheSessionEnds(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("waiting")
	done := h.s.takeTurn(v.ID)
	var wg sync.WaitGroup
	h.hookLater(&wg, v.ID, 2, oneEvent("assistant_message", `{"text":"late"}`))
	if _, err := h.s.End(context.Background(), v.ID); err != nil {
		t.Fatal(err)
	}
	done()
	wg.Wait()
	if len(h.events(v.ID, "assistant_message")) != 0 || h.get(v.ID).State != StateEnded {
		t.Error("the waiting event was kept")
	}
}

func TestF14_anEventOfTheOldProcessIsDroppedAfterAResume(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	v := h.settled("resumed")
	done := h.s.takeTurn(v.ID)
	var wg sync.WaitGroup
	h.hookLater(&wg, v.ID, 2, oneEvent("tool_started", `{}`))
	if _, err := h.s.End(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.s.Resume(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	// The start signal of the new process is taken although the session's turn is held.
	r := h.s.currentRun(v.ID)
	select {
	case <-r.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the new process was not noted as started")
	}
	done()
	wg.Wait()
	if len(h.events(v.ID, "tool_started")) != 0 || h.get(v.ID).State != StateAwaitingInput {
		t.Error("an event of the old process reached the resumed session")
	}
	h.hook(v.ID, oneEvent("tool_started", `{}`))
	if len(h.events(v.ID, "tool_started")) != 1 || h.get(v.ID).State != StateWorking {
		t.Error("the new process's event was dropped")
	}
}

// intakeApprovals is a fake approval service. answer fills the card and decides; the card it
// gets is the one of the context.
type intakeApprovals struct {
	mu        sync.Mutex
	asked     int
	withdrawn []string // session ids
	answer    func(ctx context.Context, card *ApprovalCard, req agent.ApprovalRequest) (agent.Decision, error)
}

func (a *intakeApprovals) use(c *Config) { c.Approvals = a }

func (a *intakeApprovals) Ask(ctx context.Context, _ Session, req agent.ApprovalRequest) (agent.Decision, error) {
	a.mu.Lock()
	a.asked++
	answer := a.answer
	a.mu.Unlock()
	if answer == nil {
		return agent.Decision{Behavior: decisionTerminal}, nil
	}
	return answer(ctx, ApprovalCardFrom(ctx), req)
}

func (a *intakeApprovals) Withdraw(_ context.Context, sessionID, _ string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.withdrawn = append(a.withdrawn, sessionID)
}

func (a *intakeApprovals) withdrawals() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.withdrawn)
}

func (a *intakeApprovals) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.asked
}

// decides answers at once with a behavior and what the card is to say.
func (a *intakeApprovals) decides(d agent.Decision, state, device string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.answer = func(_ context.Context, card *ApprovalCard, _ agent.ApprovalRequest) (agent.Decision, error) {
		card.State, card.ByDevice = state, device
		return d, err
	}
}

// waits makes Ask allow only once release is closed; asked gets a value when it waits.
func (a *intakeApprovals) waits() (asked, release chan struct{}) {
	asked, release = make(chan struct{}, 1), make(chan struct{})
	a.mu.Lock()
	defer a.mu.Unlock()
	a.answer = func(_ context.Context, card *ApprovalCard, _ agent.ApprovalRequest) (agent.Decision, error) {
		asked <- struct{}{}
		<-release
		card.State, card.ByDevice = approvalAllowed, "Asha's phone"
		return agent.Decision{Behavior: decisionAllow}, nil
	}
	return asked, release
}

// permission makes a permission request and returns the reply.
func (h *runHarness) permission(ctx context.Context, id, secret string) string {
	out, err := h.s.Hook(ctx, id, intakeHook("PermissionRequest", intakeCall{Approval: true, Secret: secret}))
	if err != nil {
		h.t.Errorf("Hook: %v", err)
	}
	return string(out)
}

type resolvedCard struct {
	ApprovalID string  `json:"approval_id"`
	State      string  `json:"state"`
	ByDevice   *string `json:"by_device"`
}

func (h *runHarness) resolved(id string) resolvedCard {
	h.t.Helper()
	list := h.events(id, "approval_resolved")
	if len(list) == 0 {
		h.t.Fatal("no approval_resolved event")
	}
	var c resolvedCard
	if err := json.Unmarshal(list[len(list)-1].Payload, &c); err != nil {
		h.t.Fatal(err)
	}
	return c
}

func TestF15_bothCardsAreOfOneApproval(t *testing.T) {
	approvals := &intakeApprovals{}
	h := newRunHarness(t, approvals.use)
	v := h.settled("cards")
	var card ApprovalCard
	approvals.answer = func(_ context.Context, c *ApprovalCard, req agent.ApprovalRequest) (agent.Decision, error) {
		card = *c
		if h.get(v.ID).State != StateAwaitingApproval {
			t.Error("the session is not awaiting approval")
		}
		if len(req.Suggestions) != 1 || req.Suggestions[0].Raw == nil {
			t.Error("Ask did not get the request as the agent made it")
		}
		c.State, c.ByDevice = approvalAllowed, "Asha's phone"
		return agent.Decision{Behavior: decisionAllow}, nil
	}
	if got := h.permission(context.Background(), v.ID, ""); got != `{"behavior":"allow"}` {
		t.Errorf("reply = %s", got)
	}
	requested := h.events(v.ID, "approval_requested")
	if len(requested) != 1 || requested[0].Seq != card.Seq {
		t.Fatal("want one approval_requested with the card's number")
	}
	var first struct {
		ApprovalID string `json:"approval_id"`
		SessionID  string `json:"session_id"`
		Cwd        string `json:"cwd"`
	}
	if err := json.Unmarshal(requested[0].Payload, &first); err != nil {
		t.Fatal(err)
	}
	if card.ID == "" || first.ApprovalID != card.ID || h.resolved(v.ID).ApprovalID != card.ID {
		t.Error("the cards do not share the id")
	}
	if first.SessionID != v.ID || first.Cwd != v.Workdir {
		t.Error("the card names another session or folder")
	}
	if h.get(v.ID).State != StateWorking {
		t.Error("the session is not working after the decision")
	}
}

func TestF15_eachOutcomeHasItsCard(t *testing.T) {
	for _, c := range []struct {
		name          string
		decision      agent.Decision
		state, device string
		reply         string
		want          State
	}{
		{"allowed", agent.Decision{Behavior: decisionAllow}, approvalAllowed, "Asha's phone", `{"behavior":"allow"}`, StateWorking},
		{"denied", agent.Decision{Behavior: decisionDeny}, approvalDenied, "Asha's phone", `{"behavior":"deny"}`, StateWorking},
		{"stopped", agent.Decision{Behavior: decisionDeny, Interrupt: true}, approvalDenied, "Asha's phone", `{"behavior":"deny"}`, StateAwaitingInput},
		{"deferred", agent.Decision{Behavior: decisionTerminal}, approvalDeferred, "", `{}`, StateWorking},
		{"expired", agent.Decision{Behavior: decisionTerminal}, approvalExpired, "", `{}`, StateWorking},
	} {
		t.Run(c.name, func(t *testing.T) {
			approvals := &intakeApprovals{}
			h := newRunHarness(t, approvals.use)
			v := h.settled(c.name)
			approvals.decides(c.decision, c.state, c.device, nil)
			if got := h.permission(context.Background(), v.ID, ""); got != c.reply {
				t.Errorf("reply = %s", got)
			}
			card := h.resolved(v.ID)
			if card.State != c.state {
				t.Errorf("card state = %s", card.State)
			}
			if c.device == "" && card.ByDevice != nil || c.device != "" && (card.ByDevice == nil || *card.ByDevice != c.device) {
				t.Error("the card has the wrong device")
			}
			if got := h.get(v.ID).State; got != c.want {
				t.Errorf("state = %s, want %s", got, c.want)
			}
		})
	}
}

func TestF15_nothingAllowsWithoutAStoredAllow(t *testing.T) {
	allow := agent.Decision{Behavior: decisionAllow}
	for _, c := range []struct {
		name     string
		decision agent.Decision
		state    string
		err      error
		card     string
	}{
		{"error", allow, "", errors.New("boom"), approvalDeferred},
		{"unset state", allow, "", nil, approvalDeferred},
		{"unknown state", allow, "yes", nil, approvalDeferred},
		{"allow but denied", allow, approvalDenied, nil, approvalDenied},
		{"allow but expired", allow, approvalExpired, nil, approvalExpired},
		{"deny but unset", agent.Decision{Behavior: decisionDeny, Interrupt: true}, "", nil, approvalDeferred},
	} {
		t.Run(c.name, func(t *testing.T) {
			approvals := &intakeApprovals{}
			h := newRunHarness(t, approvals.use)
			v := h.settled("closed")
			approvals.decides(c.decision, c.state, "", c.err)
			if got := h.permission(context.Background(), v.ID, ""); got != `{}` {
				t.Errorf("reply = %s", got)
			}
			if got := h.resolved(v.ID).State; got != c.card {
				t.Errorf("card state = %s, want %s", got, c.card)
			}
		})
	}
}

func TestF15_5_aDecisionThatCannotBeEncodedLeavesItToTheTerminal(t *testing.T) {
	approvals := &intakeApprovals{}
	h := newRunHarness(t, approvals.use)
	v := h.settled("unencodable")
	approvals.decides(agent.Decision{Behavior: decisionDeny, Message: "unencodable"}, approvalDenied, "Asha's phone", nil)
	if got := h.permission(context.Background(), v.ID, ""); got != `{}` {
		t.Errorf("reply = %s", got)
	}
	if h.resolved(v.ID).State != approvalDenied || h.get(v.ID).State != StateAwaitingApproval {
		t.Fatal("want the card and a session that still awaits approval")
	}
	// The answer in the terminal shows in what the agent does next.
	h.hook(v.ID, oneEvent("turn_finished", `{}`))
	if h.get(v.ID).State != StateAwaitingInput {
		t.Error("the answer in the terminal did not move the session")
	}
}

func TestF15_aWaitingApprovalHoldsUpNothing(t *testing.T) {
	approvals := &intakeApprovals{}
	h := newRunHarness(t, approvals.use)
	v, other := h.settled("asking"), h.settled("busy")
	asked, release := approvals.waits()
	reply := make(chan string, 1)
	go func() { reply <- h.permission(context.Background(), v.ID, "") }()
	<-asked
	h.hook(other.ID, oneEvent("tool_started", `{}`))
	h.hook(v.ID, oneEvent("assistant_message", `{"text":"meanwhile"}`))
	if len(h.events(v.ID, "assistant_message")) != 1 || h.get(other.ID).State != StateWorking {
		t.Error("an event was held up")
	}
	close(release)
	if got := <-reply; got != `{"behavior":"allow"}` {
		t.Errorf("reply = %s", got)
	}
}

func TestF15_aSessionThatEndsOrRestartsWhileAskingGetsNoDecision(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run("resume "+strconv.FormatBool(resume), func(t *testing.T) {
			approvals := &intakeApprovals{}
			h := newRunHarness(t, approvals.use)
			ctx := context.Background()
			v := h.settled("gone")
			asked, release := approvals.waits()
			reply := make(chan string, 1)
			go func() { reply <- h.permission(ctx, v.ID, "") }()
			<-asked
			if _, err := h.s.End(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			if resume {
				if _, err := h.s.Resume(ctx, v.ID); err != nil {
					t.Fatal(err)
				}
			}
			before := h.get(v.ID)
			close(release)
			if got := <-reply; got != `{}` {
				t.Errorf("reply = %s", got)
			}
			after := h.get(v.ID)
			if len(h.events(v.ID, "approval_resolved")) != 0 || after.State != before.State || after.LastSeq != before.LastSeq {
				t.Error("a late decision stored or moved something")
			}
		})
	}
}

func TestF15_aSessionThatEndsWithdrawsItsApprovalsOnce(t *testing.T) {
	for _, want := range []State{StateEnded, StateFailed} {
		t.Run(string(want), func(t *testing.T) {
			approvals := &intakeApprovals{}
			h := newRunHarness(t, approvals.use)
			ctx := context.Background()
			v := h.settled("withdrawn")
			h.settled("other")
			if got := approvals.withdrawals(); len(got) != 0 {
				t.Fatalf("withdrawn %v before an end", got)
			}
			if want == StateEnded {
				if _, err := h.s.End(ctx, v.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				proc, _ := h.process(v.ID)
				proc.Exit(9)
			}
			h.waitState(v.ID, want)
			// The state is written just before the withdrawal.
			h.until("the withdrawal", func() bool { return len(approvals.withdrawals()) > 0 })
			// The end of a session that is over does nothing more.
			if _, err := h.s.End(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			if got := approvals.withdrawals(); !slices.Equal(got, []string{v.ID}) {
				t.Errorf("withdrawn %v, want the ended session once", got)
			}
		})
	}
}

func TestF15_askSeesTheHookClientLeave(t *testing.T) {
	approvals := &intakeApprovals{}
	h := newRunHarness(t, approvals.use)
	v := h.settled("left")
	asked := make(chan struct{})
	approvals.answer = func(ctx context.Context, card *ApprovalCard, _ agent.ApprovalRequest) (agent.Decision, error) {
		close(asked)
		select {
		case <-ctx.Done():
			card.State = approvalDeferred
		case <-time.After(5 * time.Second):
			t.Error("the context of Ask did not end")
		}
		return agent.Decision{Behavior: decisionTerminal}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reply := make(chan string, 1)
	go func() { reply <- h.permission(ctx, v.ID, "") }()
	<-asked
	cancel()
	if got := <-reply; got != `{}` {
		t.Errorf("reply = %s", got)
	}
	// What happened is still recorded.
	if h.resolved(v.ID).State != approvalDeferred {
		t.Error("want a deferred card")
	}
}

func TestF15_cardsHoldNoSecretAndNoRawSuggestion(t *testing.T) {
	approvals := &intakeApprovals{}
	h := newRunHarness(t, approvals.use, intakeMasker())
	v := h.settled("secret")
	approvals.decides(agent.Decision{Behavior: decisionAllow}, approvalAllowed, intakeSecret, nil)
	h.permission(context.Background(), v.ID, intakeSecret)
	cards := append(h.events(v.ID, "approval_requested"), h.events(v.ID, "approval_resolved")...)
	if len(cards) != 2 {
		t.Fatalf("%d cards", len(cards))
	}
	for _, e := range cards {
		if p := string(e.Payload); strings.Contains(p, intakeSecret) || strings.Contains(p, intakeRaw) {
			t.Errorf("%s holds a value it must not", e.Kind)
		}
	}
	for _, s := range h.sent() {
		if p := string(s.e.Payload); strings.Contains(p, intakeSecret) || strings.Contains(p, intakeRaw) {
			t.Error("a sent event holds a value it must not")
		}
	}
}

// benchNotifier keeps when the last event was handed over.
type benchNotifier struct{ last time.Time }

func (n *benchNotifier) Notify(_ context.Context, event string, _ any, _ rpc.Audience) {
	if event == "session.event" {
		n.last = time.Now()
	}
}

type storeBench struct {
	s  *Service
	n  *benchNotifier
	id string
}

func newStoreBench(b *testing.B) storeBench {
	b.Helper()
	data := b.TempDir()
	db, err := store.Open(filepath.Join(data, "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	n := &benchNotifier{}
	s, err := New(Config{
		DB: db, Notifier: n, DataDir: data,
		Features: feature.New([]string{string(feature.Sessions)}, slog.New(slog.DiscardHandler)),
		Agents:   func(string) (agent.AgentAdapter, bool) { return &runAdapter{}, true },
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Asha', 'owner', 1)`, []any{storeMember}},
		{`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'P', '/p', 'main', 1)`, []any{storeProject}},
	} {
		if _, err := db.Exec(q.query, q.args...); err != nil {
			b.Fatal(err)
		}
	}
	v, err := s.insertRow(context.Background(), Session{
		ID: "00000000-0000-4000-8000-000000000001", ProjectID: storeProject, MemberID: storeMember,
		Agent: "stub-agent", Name: "bench", Workdir: "/w", Isolated: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	return storeBench{s: s, n: n, id: v.ID}
}

func BenchmarkHookToNotifier(b *testing.B) {
	h := newStoreBench(b)
	ev := oneEvent("tool_started", `{"tool_use_id":"t","tool":"Bash","input":{"command":"ls"}}`)
	var took []time.Duration
	for b.Loop() {
		start := time.Now()
		if _, err := h.s.Hook(context.Background(), h.id, ev); err != nil {
			b.Fatal(err)
		}
		took = append(took, h.n.last.Sub(start))
	}
	slices.Sort(took)
	median := took[len(took)/2]
	b.ReportMetric(float64(median.Microseconds()), "median-µs")
	if median >= 20*time.Millisecond {
		b.Errorf("median %v, want under 20ms", median)
	}
}
