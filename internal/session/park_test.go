package session

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/terminal"
)

// restart stands for a daemon that goes away and comes back: the service and the terminals
// end as they are, and new ones open the same database. Nothing is parked or resumed yet.
func (h *runHarness) restart() {
	h.t.Helper()
	cfg := h.s.cfg
	if err := h.s.Close(); err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.m.Shutdown(ctx); err != nil {
		h.t.Fatal(err)
	}
	h.stubs.Wait()
	m, err := terminal.New(terminal.Config{DB: cfg.DB, Logger: cfg.Logger, Spawner: h, Env: runEnv{}})
	if err != nil {
		h.t.Fatal(err)
	}
	h.m, h.hooks = m, &runHooks{tokens: map[string]string{}}
	cfg.Terminals, cfg.Hooks = h.m, h.hooks
	if h.s, err = New(cfg); err != nil {
		h.t.Fatal(err)
	}
	h.connect()
}

// boot does what the daemon does at its start.
func (h *runHarness) boot() {
	h.t.Helper()
	if err := h.s.Recover(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	h.s.ResumeParked()
}

func (h *runHarness) resumed(id string) {
	h.t.Helper()
	h.until("the resumed event", func() bool { return len(h.events(id, "resumed")) > 0 })
}

// working starts a session with a prompt and waits until its turn runs.
func (h *runHarness) working(name string) Session {
	h.t.Helper()
	v := h.start(runRequest(storeProject, name, "a task"))
	h.until("a working session with its prompt", func() bool {
		return h.get(v.ID).State == StateWorking && len(h.events(v.ID, "user_prompt")) == 1
	})
	return h.get(v.ID)
}

func (h *runHarness) history(id string) []EventRecord {
	h.t.Helper()
	list, err := h.s.Events(context.Background(), id, 0, 0, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	for i, e := range list {
		if e.Seq != int64(i+1) {
			h.t.Fatalf("event %d has number %d", i+1, e.Seq)
		}
	}
	return list
}

// counts checks how many events of each kind a session has.
func (h *runHarness) counts(id string, want map[string]int) {
	h.t.Helper()
	for kind, n := range want {
		if got := len(h.events(id, kind)); got != n {
			h.t.Errorf("%d %s events, want %d", got, kind, n)
		}
	}
}

func TestF13_3_waitingSessionComesBackAsItWas(t *testing.T) {
	h := newRunHarness(t)
	h.reports = true
	v := h.working("waits")
	if _, err := h.s.Interrupt(context.Background(), v.ID); err != nil {
		t.Fatal(err)
	}
	before := h.history(v.ID)

	h.restart()
	h.boot()
	h.resumed(v.ID)

	got := h.get(v.ID)
	if got.State != StateAwaitingInput || got.TerminalID == v.TerminalID {
		t.Fatalf("state %s, terminal reused: %v", got.State, got.TerminalID == v.TerminalID)
	}
	after := h.history(v.ID)
	if len(after) < len(before) || !slices.EqualFunc(before, after[:len(before)], func(a, b EventRecord) bool {
		return a.Seq == b.Seq && a.Kind == b.Kind && string(a.Payload) == string(b.Payload)
	}) {
		t.Fatal("the history changed")
	}
	h.counts(v.ID, map[string]int{"parked": 1, "resumed": 1, "turn_failed": 0})
	if p := string(h.events(v.ID, "resumed")[0].Payload); p != `{"reason":"daemon_restart"}` {
		t.Errorf("resumed payload = %s", p)
	}
	if _, spec := h.process(v.ID); spec.Argv[1] != "--resume" || len(runTokens(spec.Env)) != 1 {
		t.Error("want the agent's own resume with a token")
	}
	if h.hooks.live() != 1 {
		t.Error("want one valid token")
	}
}

func TestF13_workingSessionIsReportedInterruptedOnce(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	h.reports = true
	v := h.working("busy")

	h.restart()
	for range 2 {
		if err := h.s.Recover(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if h.get(v.ID).State != StateParked {
		t.Fatal("a cut-off session is not parked")
	}
	// A daemon that died after the events and before the state does it all again.
	if _, err := h.s.setRowState(ctx, v.ID, StateWorking); err != nil {
		t.Fatal(err)
	}
	h.boot()
	h.resumed(v.ID)

	if got := h.get(v.ID).State; got != StateAwaitingInput {
		t.Fatalf("state = %s", got)
	}
	h.history(v.ID)
	h.counts(v.ID, map[string]int{"turn_failed": 1, "parked": 1, "resumed": 1})
	if p := string(h.events(v.ID, "turn_failed")[0].Payload); p != `{"reason":"interrupted"}` {
		t.Errorf("turn_failed payload = %s", p)
	}
}

func TestF13_oneFailedResumeDoesNotStopTheOthers(t *testing.T) {
	h := newRunHarness(t)
	broken, second, third := h.idle("one"), h.idle("two"), h.idle("three")
	if err := os.RemoveAll(broken.Workdir); err != nil {
		t.Fatal(err)
	}

	h.restart()
	h.boot()
	h.resumed(second.ID)
	h.resumed(third.ID)

	if got := h.waitState(broken.ID, StateFailed); got.EndReason != errFolderGone.Message {
		t.Errorf("end reason = %q", got.EndReason)
	}
	h.counts(broken.ID, map[string]int{"resumed": 0, "session_ended": 1})
	for _, v := range []Session{second, third} {
		if h.get(v.ID).State != StateAwaitingInput {
			t.Error("another session did not come back")
		}
	}
	if h.fake.Count() != 5 || h.hooks.live() != 2 {
		t.Errorf("%d processes and %d tokens, want 5 and 2", h.fake.Count(), h.hooks.live())
	}
}

func TestF05_2_parkTwoAndResumeTwo(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	h.reports = true
	busy, waiting, ended := h.working("busy"), h.idle("waiting"), h.idle("ended")
	if _, err := h.s.End(ctx, ended.ID); err != nil {
		t.Fatal(err)
	}

	n, err := h.s.Park(ctx)
	if err != nil || n != 2 {
		t.Fatalf("Park = %d, %v", n, err)
	}
	h.nothingRuns()
	for _, v := range []Session{busy, waiting} {
		if h.get(v.ID).State != StateParked {
			t.Error("a session is not parked")
		}
		h.counts(v.ID, map[string]int{"parked": 1, "session_ended": 0})
	}
	if n, err := h.s.Park(ctx); err != nil || n != 0 {
		t.Fatalf("second Park = %d, %v", n, err)
	}

	h.restart()
	h.boot()
	h.resumed(busy.ID)
	h.resumed(waiting.ID)

	for _, v := range []Session{busy, waiting} {
		if h.get(v.ID).State != StateAwaitingInput {
			t.Error("a session did not come back")
		}
		h.history(v.ID)
		h.counts(v.ID, map[string]int{"parked": 1, "resumed": 1})
	}
	h.counts(busy.ID, map[string]int{"turn_failed": 1})
	h.counts(waiting.ID, map[string]int{"turn_failed": 0})
	if h.get(ended.ID).State != StateEnded || h.fake.Count() != 5 {
		t.Error("a session that had ended was resumed")
	}
}

func TestF13_aParkThatFailsResumesWhatItParked(t *testing.T) {
	h := newRunHarness(t)
	first, second := h.idle("first"), h.idle("second")
	if _, err := h.s.cfg.DB.Exec(`CREATE TRIGGER park_refused BEFORE INSERT ON session_events
		WHEN NEW.kind = 'parked' AND NEW.session_id = '` + first.ID + `'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	n, err := h.s.Park(context.Background())
	if err == nil || n != 2 {
		t.Fatalf("Park = %d, %v, want 2 and an error", n, err)
	}
	for _, v := range []Session{first, second} {
		h.resumed(v.ID)
		if h.get(v.ID).State != StateAwaitingInput {
			t.Error("a session stayed parked although the daemon does not restart")
		}
		h.history(v.ID)
	}
}

func TestF13_aStartingSessionWithoutATerminalFails(t *testing.T) {
	h := newRunHarness(t)
	h.trees.block = make(chan struct{})
	v := h.start(runRequest(storeProject, "early", "a task"))
	<-h.trees.preparing
	if n, err := h.s.Park(context.Background()); err != nil || n != 1 {
		t.Fatalf("Park = %d, %v", n, err)
	}
	h.restart()
	h.boot()
	if got := h.waitState(v.ID, StateFailed); got.EndReason != noTerminalReason {
		t.Errorf("end reason = %q", got.EndReason)
	}
	if h.fake.Count() != 0 {
		t.Error("an agent was started")
	}
}

func TestF13_pendingApprovalsAreDeferred(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	v := h.idle("asking")
	for _, st := range []State{StateWorking, StateAwaitingApproval} {
		if err := h.s.SetState(ctx, v.ID, st, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.s.cfg.DB.Exec(`INSERT INTO approvals (id, session_id, seq, tool_name, tool_input, state, created_at)
		VALUES ('01J0000000000000000000000A', ?, 1, 't', '{}', 'pending', 1)`, v.ID); err != nil {
		t.Fatal(err)
	}

	h.restart()
	h.boot()
	h.resumed(v.ID)

	var state string
	if err := h.s.cfg.DB.QueryRow(`SELECT state FROM approvals WHERE session_id = ?`, v.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "deferred" {
		t.Errorf("approval state = %s", state)
	}
	if list := h.events(v.ID, "approval_resolved"); len(list) != 1 {
		t.Errorf("%d approval_resolved events, want one: a device would offer the request forever", len(list))
	}
	// The agent does not ask again, so nothing would ever move the session out of awaiting_approval.
	if got := h.get(v.ID).State; got != StateAwaitingInput {
		t.Errorf("state = %s, want awaiting_input", got)
	}
	if n := len(h.events(v.ID, "turn_failed")); n != 1 {
		t.Errorf("%d turn_failed events, want one for the turn that was cut off", n)
	}
}

func TestF13_resumesTwoAtATimeOldestFirst(t *testing.T) {
	clk := clock.NewFake(time.UnixMilli(1_765_000_000_000))
	h := newRunHarness(t, func(c *Config) { c.Clock = clk })
	var ids []string
	for _, name := range []string{"one", "two", "three"} {
		ids = append(ids, h.idle(name).ID)
		clk.Advance(time.Second)
	}
	h.restart()
	h.silent = true
	h.boot()

	h.until("two agents waiting to start", func() bool { return h.fake.Count() == 5 && clk.Pending() == 2 })
	first := []string{h.fake.Spec(3).Argv[2], h.fake.Spec(4).Argv[2]}
	if !slices.Contains(first, ids[0]) || !slices.Contains(first, ids[1]) {
		t.Fatal("the two oldest were not resumed first")
	}
	clk.Advance(startWait)
	h.until("the third agent", func() bool { return h.fake.Count() == 6 })
	if h.fake.Spec(5).Argv[2] != ids[2] {
		t.Error("the newest was not resumed last")
	}
}

func TestF13_archiveEndsTheSessionsOfTheProject(t *testing.T) {
	h := newRunHarness(t)
	ctx := context.Background()
	first, second := h.idle("first"), h.idle("second")
	other := h.waitState(h.start(runRequest(storeOther, "other", "")).ID, StateAwaitingInput)

	h.s.EndProject(ctx, storeProject)

	for _, v := range []Session{first, second} {
		if h.get(v.ID).State != StateEnded {
			t.Error("a session of the archived project did not end")
		}
		if proc, _ := h.process(v.ID); !proc.Exited() {
			t.Error("its agent still runs")
		}
		if _, err := os.Stat(v.Workdir); err != nil {
			t.Errorf("the worktree is gone: %v", err)
		}
	}
	if h.trees.removed != 0 || h.get(other.ID).State != StateAwaitingInput {
		t.Error("a worktree was removed or another project's session ended")
	}

	// A parked session ends too.
	h.restart()
	if err := h.s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	h.s.EndProject(ctx, storeOther)
	if h.get(other.ID).State != StateEnded {
		t.Error("a parked session of an archived project did not end")
	}
}

func TestF13_aParkedSessionOfAnArchivedProjectEnds(t *testing.T) {
	h := newRunHarness(t)
	v := h.idle("archived")
	h.restart()
	if _, err := h.s.cfg.DB.Exec(`UPDATE projects SET archived_at = 1 WHERE id = ?`, storeProject); err != nil {
		t.Fatal(err)
	}
	h.boot()
	h.waitState(v.ID, StateEnded)
	if h.fake.Count() != 1 {
		t.Error("an agent of an archived project was started")
	}
}

func TestF13_switchOffParksAndResumesNothing(t *testing.T) {
	h := newRunHarness(t, func(c *Config) { c.Features = nil })
	ctx := context.Background()
	v, err := h.s.insertRow(ctx, Session{
		ID: "00000000-0000-4000-8000-000000000001", ProjectID: storeProject, MemberID: storeMember,
		Agent: "stub-agent", Name: "off", State: StateWorking, Workdir: h.data, Isolated: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := h.s.Park(ctx); err != nil || n != 0 {
		t.Fatalf("Park = %d, %v", n, err)
	}
	h.boot()
	h.s.EndProject(ctx, storeProject)
	got := h.get(v.ID)
	if got.State != StateWorking || got.LastSeq != 0 || h.fake.Count() != 0 {
		t.Error("something was parked, resumed or ended")
	}
}
