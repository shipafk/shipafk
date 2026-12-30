package session

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"sync"

	"github.com/shipafk/shipafk/internal/agent"
)

// openToolsMax bounds what is remembered of the tool calls of a run whose end is not reported.
const openToolsMax = 200

// openTools follows the tool calls of a run. The agent also asks in its own terminal, and it
// lets the hook that asks here go on when the member answers there. What the agent does next
// then says that the request is answered.
type openTools struct {
	mu    sync.Mutex
	calls []*openTool
}

type openTool struct {
	id, tool string
	input    []byte
	// answered ends the request that waits for the decision on this call; nil without one.
	answered context.CancelFunc
}

// follow reads one event of the agent, unmasked. The caller has the session's turn.
func (o *openTools) follow(ev agent.Event) {
	var p struct {
		ID     string          `json:"tool_use_id"`
		Tool   string          `json:"tool"`
		Input  json.RawMessage `json:"input"`
		Reason string          `json:"reason"`
	}
	switch ev.Kind {
	case "tool_started", "tool_finished", "tool_failed", "turn_finished", "turn_failed", "needs_input":
		if json.Unmarshal(ev.Payload, &p) != nil {
			return
		}
	default:
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	switch ev.Kind {
	case "tool_started":
		if p.ID == "" {
			return
		}
		if len(o.calls) == openToolsMax {
			o.end(o.calls[0])
		}
		o.calls = append(o.calls, &openTool{id: p.ID, tool: p.Tool, input: sameForm(p.Input)})
	case "tool_finished", "tool_failed":
		if i := slices.IndexFunc(o.calls, func(c *openTool) bool { return c.id == p.ID }); i >= 0 {
			o.end(o.calls[i])
		}
	// A turn does not end while its question is open, so it was answered: this is how a "no" in
	// the terminal is seen. A task in the background may still ask after the turn. A new prompt
	// says nothing, because the agent takes it into its queue while it asks.
	case "turn_finished", "turn_failed":
		if ev.Background == nil || *ev.Background == 0 {
			o.endAll()
		}
	case "needs_input":
		if p.Reason == "idle_prompt" {
			o.endAll()
		}
	}
}

// asks says whether a request still waits for its answer.
func (o *openTools) asks() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.ContainsFunc(o.calls, func(c *openTool) bool { return c.answered != nil })
}

// endAll ends every request. The caller holds mu.
func (o *openTools) endAll() {
	for len(o.calls) > 0 {
		o.end(o.calls[0])
	}
}

// end forgets a call and ends its request. The caller holds mu.
func (o *openTools) end(c *openTool) {
	o.calls = slices.DeleteFunc(o.calls, func(have *openTool) bool { return have == c })
	if c.answered != nil {
		c.answered()
	}
}

// waiting ties a request to the call it is about, which the agent does not name. The context
// it returns ends when the agent goes on with that call, or without it. Two equal calls at
// once are taken in their order. A request that fits no call only has ctx.
func (o *openTools) waiting(ctx context.Context, req agent.ApprovalRequest) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	input := sameForm(req.Input)
	o.mu.Lock()
	defer o.mu.Unlock()
	i := slices.IndexFunc(o.calls, func(c *openTool) bool {
		return c.answered == nil && c.tool == req.Tool && bytes.Equal(c.input, input)
	})
	if i < 0 {
		return ctx, cancel
	}
	o.calls[i].answered = cancel
	return ctx, cancel
}

// sameForm writes a value in one form, because the same input comes with other spaces, another
// order and other escapes in the two calls.
func sameForm(v json.RawMessage) []byte {
	d := json.NewDecoder(bytes.NewReader(v))
	d.UseNumber()
	var value any
	if d.Decode(&value) != nil {
		return v
	}
	b, err := json.Marshal(value)
	if err != nil {
		return v
	}
	return b
}
