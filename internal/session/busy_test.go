package session

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
)

// backgroundAdapter is the stub adapter with a "Report" call: the end of a turn, with the
// number of background tasks when the call names one.
type backgroundAdapter struct{ agent.AgentAdapter }

func (a backgroundAdapter) Normalize(raw agent.HookEvent) ([]agent.Event, *agent.ApprovalRequest, error) {
	if raw.Name != "Report" {
		return a.AgentAdapter.Normalize(raw)
	}
	var call struct {
		Tasks *int `json:"tasks"`
	}
	if err := json.Unmarshal(raw.Raw, &call); err != nil {
		return nil, nil, err
	}
	return []agent.Event{{Kind: "turn_finished", Payload: json.RawMessage(`{}`), Background: call.Tasks}}, nil, nil
}

func newBusyHarness(t *testing.T) (*runHarness, *clock.Fake) {
	t.Helper()
	clk := clock.NewFake(time.Unix(1765000000, 0))
	h := newRunHarness(t, func(c *Config) {
		c.Clock = clk
		agents := c.Agents
		c.Agents = func(id string) (agent.AgentAdapter, bool) {
			a, ok := agents(id)
			return backgroundAdapter{a}, ok
		}
	})
	return h, clk
}

func report(tasks string) agent.HookEvent {
	return agent.HookEvent{Name: "Report", Raw: json.RawMessage(tasks)}
}

func wantBusy(t *testing.T, h *runHarness, want bool, what string) {
	t.Helper()
	reason, busy := h.s.Busy()
	if busy != want || (reason != "") != want {
		t.Errorf("%s: Busy = %q, %v; want busy %v", what, reason, busy, want)
	}
}

func TestF32_busyWhileStartingOrWorking(t *testing.T) {
	h, _ := newBusyHarness(t)
	wantBusy(t, h, false, "no session")
	v := h.settled("busy")
	wantBusy(t, h, false, "waiting for input")
	if err := h.s.SetState(context.Background(), v.ID, StateWorking, ""); err != nil {
		t.Fatal(err)
	}
	wantBusy(t, h, true, "working")
	if _, err := h.s.cfg.DB.Exec(`UPDATE sessions SET state = 'starting' WHERE id = ?`, v.ID); err != nil {
		t.Fatal(err)
	}
	wantBusy(t, h, true, "starting")
	if _, err := h.s.cfg.DB.Exec(`UPDATE sessions SET state = 'awaiting_approval' WHERE id = ?`, v.ID); err != nil {
		t.Fatal(err)
	}
	wantBusy(t, h, false, "waiting for an approval")
}

func TestF32_backgroundTasksKeepASessionBusyForFourHours(t *testing.T) {
	h, clk := newBusyHarness(t)
	v := h.settled("background")
	h.hook(v.ID, report(`{"tasks":2}`))
	if st := h.get(v.ID).State; st != StateAwaitingInput {
		t.Fatalf("state %s, want awaiting_input", st)
	}
	wantBusy(t, h, true, "after the report")
	clk.Advance(4*time.Hour - time.Second)
	wantBusy(t, h, true, "before the four hours")
	clk.Advance(time.Second)
	wantBusy(t, h, false, "after the four hours")

	h.hook(v.ID, report(`{"tasks":1}`))
	wantBusy(t, h, true, "a later report starts the time again")
	h.hook(v.ID, report(`{}`))
	wantBusy(t, h, true, "a report without a count keeps the old one")
	h.hook(v.ID, report(`{"tasks":0}`))
	wantBusy(t, h, false, "an empty list")
}

func TestF32_backgroundTasksEndWithTheProcess(t *testing.T) {
	h, _ := newBusyHarness(t)
	v := h.settled("parked")
	h.hook(v.ID, report(`{"tasks":1}`))
	wantBusy(t, h, true, "with a task")
	if _, err := h.s.Park(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantBusy(t, h, false, "parked")
	h.s.ResumeParked()
	h.waitState(v.ID, StateAwaitingInput)
	wantBusy(t, h, false, "a new process starts without tasks")
}

func TestF32_sessionsThatCannotBeReadAreBusy(t *testing.T) {
	h, _ := newBusyHarness(t)
	if err := h.s.cfg.DB.Close(); err != nil {
		t.Fatal(err)
	}
	wantBusy(t, h, true, "closed database")
}
