package session

import (
	"context"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
)

// A member who answers in the agent's own terminal is not asked again on the devices.
func TestF15_anAnswerInTheTerminalClosesTheRequest(t *testing.T) {
	for name, next := range map[string]agent.HookEvent{
		"it runs":           oneEvent("tool_finished", `{"tool_use_id":"b"}`),
		"it runs and fails": oneEvent("tool_failed", `{"tool_use_id":"b"}`),
		"the turn ends":     oneEvent("turn_finished", `{}`),
		"it waits again":    oneEvent("needs_input", `{"reason":"idle_prompt"}`),
	} {
		t.Run(name, func(t *testing.T) {
			approvals := &intakeApprovals{}
			h := newRunHarness(t, approvals.use)
			v := h.settled("asking")
			asked := make(chan struct{})
			approvals.mu.Lock()
			approvals.answer = func(ctx context.Context, card *ApprovalCard, _ agent.ApprovalRequest) (agent.Decision, error) {
				close(asked)
				select {
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
					t.Error("the request still waits")
				}
				card.State = approvalDeferred
				return agent.Decision{Behavior: decisionTerminal}, nil
			}
			approvals.mu.Unlock()

			h.hook(v.ID, oneEvent("tool_started", `{"tool_use_id":"a","tool":"Bash","input":{"command":"pwd"}}`))
			h.hook(v.ID, oneEvent("tool_started", `{"tool_use_id":"b","tool":"Bash","input":{ "command": "ls " }}`))
			reply := make(chan string, 1)
			go func() { reply <- h.permission(context.Background(), v.ID, "") }()
			<-asked
			// Another call that ends says nothing about this one.
			h.hook(v.ID, oneEvent("tool_finished", `{"tool_use_id":"a"}`))
			h.hook(v.ID, oneEvent("needs_input", `{"reason":"agent_needs_input"}`))
			// The agent queues a prompt that comes while it asks. The question stays open.
			h.hook(v.ID, oneEvent("user_prompt", `{"text":"and then this"}`))
			if got := h.get(v.ID).State; got != StateAwaitingApproval {
				t.Errorf("the session is %s while its question is open", got)
			}
			select {
			case <-reply:
				t.Fatal("the request was closed too early")
			case <-time.After(50 * time.Millisecond):
			}

			h.hook(v.ID, next)
			if got := <-reply; got != `{}` {
				t.Errorf("reply = %s", got)
			}
			if card := h.resolved(v.ID); card.State != approvalDeferred || card.ByDevice != nil {
				t.Errorf("card = %+v", card)
			}
			if got := h.get(v.ID).State; got == StateAwaitingApproval {
				t.Error("the session still waits for an answer")
			}
		})
	}
}

// The call and the request come from two hooks, which escape and order their input differently.
func TestF15_aRequestFindsItsCall(t *testing.T) {
	var o openTools
	o.follow(agent.Event{Kind: "tool_started", Payload: []byte(`{"tool_use_id":"a","tool":"Bash","input":{"command":"echo 1 \u003e f","n":12345678901234567890}}`)})
	ctx, cancel := o.waiting(context.Background(), agent.ApprovalRequest{Tool: "Bash", Input: []byte(`{ "n": 12345678901234567890, "command": "echo 1 > f" }`)})
	defer cancel()
	other, stop := o.waiting(context.Background(), agent.ApprovalRequest{Tool: "Bash", Input: []byte(`{"command":"echo 2 > f"}`)})
	defer stop()
	o.follow(agent.Event{Kind: "tool_finished", Payload: []byte(`{"tool_use_id":"a"}`)})
	if ctx.Err() == nil || other.Err() != nil {
		t.Errorf("the request about the call: %v, another one: %v", ctx.Err(), other.Err())
	}
}

func TestF15_openToolCallsAreBounded(t *testing.T) {
	var o openTools
	for range openToolsMax + 50 {
		o.follow(agent.Event{Kind: "tool_started", Payload: []byte(`{"tool_use_id":"x","tool":"Bash","input":{}}`)})
	}
	if len(o.calls) != openToolsMax {
		t.Errorf("%d calls are kept", len(o.calls))
	}
	o.follow(agent.Event{Kind: "tool_started", Payload: []byte(`not json`)})
	tasks := 1
	o.follow(agent.Event{Kind: "turn_finished", Payload: []byte(`{}`), Background: &tasks})
	if len(o.calls) != openToolsMax {
		t.Error("a task in the background may still ask")
	}
	o.follow(agent.Event{Kind: "turn_finished", Payload: []byte(`{}`)})
	if len(o.calls) != 0 {
		t.Errorf("%d calls are left after the turn", len(o.calls))
	}
}
