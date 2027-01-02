package session

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/project"
)

func delta(id string, index int, final bool, text string) agent.HookEvent {
	b, _ := json.Marshal(map[string]any{"message_id": id, "index": index, "final": final, "text": text})
	return oneEvent(kindDelta, string(b))
}

func message(text string) agent.HookEvent {
	b, _ := json.Marshal(map[string]string{"text": text})
	return oneEvent(kindMessage, string(b))
}

// texts is the stored messages of the agent, in their order.
func (h *runHarness) texts(id string) []string {
	h.t.Helper()
	var out []string
	for _, e := range h.events(id, kindMessage) {
		out = append(out, decodeInto[messagePayload](h.t, e.Payload).Text)
	}
	return out
}

func (h *runHarness) turn(id, prompt string) int64 {
	h.t.Helper()
	h.hook(id, promptEvent(prompt))
	list := h.events(id, "user_prompt")
	h.hook(id, oneEvent("turn_finished", `{}`))
	return list[len(list)-1].Seq
}

func (h *runHarness) argv(id string) string {
	_, spec := h.process(id)
	return strings.Join(spec.Argv[1:], " ")
}

func TestF14_7_everyMessageOfATurnIsStoredOnce(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("messages")
	h.hook(v.ID, promptEvent("go"))
	h.hook(v.ID, delta("m1", 0, false, "I will "))
	h.hook(v.ID, delta("m1", 1, true, "look."))
	h.hook(v.ID, oneEvent("tool_started", `{"tool_use_id":"t","tool":"Read","input":{}}`))
	h.hook(v.ID, delta("m2", 1, true, " fixed.")) // out of order
	h.hook(v.ID, delta("m2", 0, false, "It is"))
	h.hook(v.ID, message("It is fixed.")) // the end of the turn says it again
	h.hook(v.ID, oneEvent("turn_finished", `{}`))
	h.hook(v.ID, delta("m2", 1, true, " fixed."))
	if got, want := h.texts(v.ID), []string{"I will look.", "It is fixed."}; !slices.Equal(got, want) {
		t.Errorf("stored %q, want %q", got, want)
	}
	// The next turn answers the same, and its pieces come after its end.
	h.hook(v.ID, promptEvent("again"))
	h.hook(v.ID, message("It is fixed."))
	h.hook(v.ID, oneEvent("turn_finished", `{}`))
	h.hook(v.ID, delta("m3", 0, true, "It is fixed."))
	if got := h.texts(v.ID); len(got) != 3 {
		t.Errorf("after an equal answer %d messages are stored, want 3: %q", len(got), got)
	}
}

func TestF14_longMessagesAreSplitAtALine(t *testing.T) {
	code := strings.Repeat("x := 1 // a line of code\n", 40)
	text := "# Title\n\n" + strings.Repeat("word ", 100) + "\n\n```go\n" + code + "```\n\nThe end."
	parts := splitMessage(text, 600)
	if len(parts) < 3 {
		t.Fatalf("%d parts", len(parts))
	}
	lines := 0
	for i, p := range parts {
		if len(p) > 600 {
			t.Errorf("part %d has %d bytes", i, len(p))
		}
		if strings.Count(p, "```")%2 != 0 {
			t.Errorf("part %d has a code block without an end: %q", i, p)
		}
		lines += strings.Count(p, "x := 1 // a line of code")
	}
	if lines != 40 {
		t.Errorf("the parts hold %d lines of code, want 40", lines)
	}
	if got := splitMessage(strings.Repeat("é", 1000), 600); strings.Join(got, "") != strings.Repeat("é", 1000) {
		t.Error("a text without a line break was changed")
	}
}

func TestF14_9_aLateReportConfirmsThePrompt(t *testing.T) {
	clk := clock.NewFake(time.UnixMilli(1_765_000_000_000))
	h := newRunHarness(t, func(c *Config) { c.Clock = clk })
	v := h.settled("late")
	done := make(chan int64, 1)
	go func() {
		seq, _ := h.s.Prompt(context.Background(), v.ID, "do it", "")
		done <- seq
	}()
	h.until("the wait", func() bool { return clk.Pending() == 2 })
	clk.Advance(confirmWait)
	seq := <-done
	if st := h.get(v.ID).State; st != StateAwaitingInput {
		t.Errorf("without a report the session is %s", st)
	}
	h.hook(v.ID, promptEvent("do it"))
	if n := len(h.events(v.ID, "user_prompt")); n != 1 {
		t.Errorf("%d cards for one prompt", n)
	}
	list := h.events(v.ID, kindConfirmed)
	if len(list) != 1 || string(list[0].Payload) != fmt.Sprintf(`{"prompt_seq":%d}`, seq) {
		t.Errorf("prompt_confirmed = %+v, want one for %d", list, seq)
	}
	if st := h.get(v.ID).State; st != StateWorking {
		t.Errorf("after the report the session is %s", st)
	}
	if h.trees.kept[seq] == "" {
		t.Error("the files before the prompt were not kept")
	}
}

func TestF14_aLargeDiffIsCutAndKeptWhole(t *testing.T) {
	h := newStoreHarness(t)
	v := h.session(storeProject, "large")
	var lines []cutLine
	for i := range 4000 {
		lines = append(lines, cutLine{"+", fmt.Sprintf("line %d of a large file \"quoted\"", i)})
	}
	diff := cutDiff{Path: "big.txt", Hunks: []cutHunk{{Header: "@@ -0,0 +1,4000 @@", Lines: lines}}}
	payload, err := json.Marshal(map[string]any{"tool_use_id": "t", "ok": true, "duration_ms": 1, "summary": map[string]any{"lines_added": 4000},
		"diff": diff, "output": nil, "truncated": false})
	if err != nil {
		t.Fatal(err)
	}
	seq := h.append(v.ID, "tool_finished", payload)
	stored := h.events(v.ID)[seq-1].Payload
	if len(stored) > maxEventPayload {
		t.Errorf("the row has %d bytes", len(stored))
	}
	got := decodeInto[struct {
		Diff cutDiff `json:"diff"`
		Cut  bool    `json:"diff_truncated"`
	}](t, stored)
	if !got.Cut || got.Diff.Path != "big.txt" || len(got.Diff.Hunks) != 1 || len(got.Diff.Hunks[0].Lines) < 100 {
		t.Errorf("the cut diff is %+v with %d hunks", got.Cut, len(got.Diff.Hunks))
	}
	if whole := decodeInto[cutDiff](t, h.blob(v.ID, seq, "diff")); len(whole.Hunks[0].Lines) != 4000 {
		t.Errorf("the blob has %d lines", len(whole.Hunks[0].Lines))
	}
}

func TestF14_noEventIsOverAFrame(t *testing.T) {
	h := newStoreHarness(t)
	v := h.session(storeProject, "frame")
	for _, kind := range []string{"user_prompt", "tool_failed", "assistant_message", "setup_warning"} {
		payload, _ := json.Marshal(map[string]any{"text": strings.Repeat("<\"\n", 60000), "error": strings.Repeat("e", 90000)})
		seq := h.append(v.ID, kind, payload)
		b, err := json.Marshal(h.events(v.ID)[seq-1])
		if err != nil || len(b) > frameMax-1024 {
			t.Errorf("%s has %d bytes, %v", kind, len(b), err)
		}
	}
}

func TestF14_8_aChangeOfTheModelStartsTheAgentAgain(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("model")
	h.turn(v.ID, "remember this")
	model, effort := "opus", "high"
	got, applied, err := h.s.Configure(context.Background(), v.ID, Change{Model: &model, Effort: &effort})
	if err != nil || !applied {
		t.Fatalf("Configure = %v, %v", applied, err)
	}
	if got.Model != "opus" || got.Effort != "high" || got.State != StateAwaitingInput || got.NextSettings != "" {
		t.Errorf("the session is %+v", got)
	}
	if a := h.argv(v.ID); a != "--resume "+v.ID+" opus high" {
		t.Errorf("the agent runs with %q", a)
	}
	if n := len(h.events(v.ID, kindSettings)); n != 1 {
		t.Errorf("%d settings_changed events", n)
	}
	if n := len(h.events(v.ID, "session_ended")) + len(h.events(v.ID, "parked")); n != 0 {
		t.Error("the change shows as an end or a restart of the session")
	}
	// The same again changes nothing and starts nothing.
	n := h.fake.Count()
	if _, applied, err := h.s.Configure(context.Background(), v.ID, Change{Model: &model}); err != nil || !applied || h.fake.Count() != n {
		t.Errorf("the same model again: %v, %v, %d processes more", applied, err, h.fake.Count()-n)
	}
	none := ""
	if got, _, err := h.s.Configure(context.Background(), v.ID, Change{Model: &none}); err != nil || got.Model != "" || got.Effort != "high" {
		t.Errorf("back to the default: %+v, %v", got, err)
	}
	bad := "bypassPermissions"
	_, _, err = h.s.Configure(context.Background(), v.ID, Change{PermissionMode: &bad})
	runCode(t, err, "invalid_argument")
}

func TestF14_8_aChangeWaitsForTheEndOfTheTurn(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("waits")
	h.hook(v.ID, promptEvent("work"))
	mode := "plan"
	got, applied, err := h.s.Configure(context.Background(), v.ID, Change{PermissionMode: &mode})
	if err != nil || applied || got.PermissionMode == "plan" || got.NextSettings == "" {
		t.Fatalf("Configure = %+v, %v, %v", got, applied, err)
	}
	if h.fake.Count() != 1 {
		t.Fatal("the agent was stopped in the middle of its turn")
	}
	model := "haiku"
	if _, _, err := h.s.Configure(context.Background(), v.ID, Change{Model: &model}); err != nil {
		t.Fatal(err)
	}
	h.hook(v.ID, oneEvent("turn_finished", `{}`))
	h.until("the change", func() bool { return h.get(v.ID).NextSettings == "" && h.fake.Count() == 2 })
	if a := h.argv(v.ID); a != "--resume "+v.ID+" plan haiku" {
		t.Errorf("the agent runs with %q", a)
	}
}

func TestF14_theModeOfTheAgentIsFollowed(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("mode")
	unlock := h.s.lockLife(v.ID)
	h.s.followMode(context.Background(), v.ID, "default") // what it has when none is stored
	h.s.followMode(context.Background(), v.ID, "acceptEdits")
	h.s.followMode(context.Background(), v.ID, "")
	unlock()
	if got := h.get(v.ID).PermissionMode; got != "acceptEdits" || len(h.events(v.ID, kindSettings)) != 1 {
		t.Errorf("mode %q with %d events", got, len(h.events(v.ID, kindSettings)))
	}
	if h.fake.Count() != 1 {
		t.Error("following the mode started the agent again")
	}
}

// A mode that checks nothing is shown, but no agent is started in it from here.
func TestF14_aModeThatChecksNothingIsShownAndNotPassedOn(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("bypass")
	unlock := h.s.lockLife(v.ID)
	h.s.followMode(context.Background(), v.ID, "bypassPermissions") // the member's own default
	unlock()
	if got := h.get(v.ID).PermissionMode; got != "bypassPermissions" || len(h.events(v.ID, kindSettings)) != 0 {
		t.Errorf("mode %q with %d events, want the default without one", got, len(h.events(v.ID, kindSettings)))
	}
	for _, mode := range []string{"dontAsk", "bypassPermissions", "something new"} {
		if got := launchMode(Session{PermissionMode: mode}); got != "" {
			t.Errorf("an agent would be started in %q", got)
		}
	}
	model := "haiku"
	if _, _, err := h.s.Configure(context.Background(), v.ID, Change{Model: &model}); err != nil {
		t.Fatal(err)
	}
	if a := h.argv(v.ID); strings.Contains(a, "bypass") || !strings.HasSuffix(a, " haiku") {
		t.Errorf("the agent runs with %q", a)
	}
}

func TestF14_autoIsChosenAndStaysWhenTheAgentStartsAgain(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("auto")
	mode, model := "auto", "haiku"
	got, applied, err := h.s.Configure(context.Background(), v.ID, Change{PermissionMode: &mode})
	if err != nil || !applied || got.PermissionMode != "auto" {
		t.Fatalf("Configure = %+v, %v, %v", got, applied, err)
	}
	if _, _, err := h.s.Configure(context.Background(), v.ID, Change{Model: &model}); err != nil {
		t.Fatal(err)
	}
	if a := h.argv(v.ID); !strings.HasSuffix(a, v.ID+" auto haiku") {
		t.Errorf("the agent runs with %q", a)
	}
	// Where the mode is not available the agent asks, and says so with its next event.
	unlock := h.s.lockLife(v.ID)
	h.s.followMode(context.Background(), v.ID, "default")
	unlock()
	if got := h.get(v.ID).PermissionMode; got != "default" {
		t.Errorf("mode %q, want the one in force", got)
	}
}

func TestF39_1_rewindTakesBackBoth(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("rewind")
	h.turn(v.ID, "first")
	second := h.turn(v.ID, "second\nwith more")
	third := h.turn(v.ID, "second")
	then := h.trees.kept[second]
	if then == "" {
		t.Fatal("the files before a prompt were not kept")
	}
	_, n, err := h.s.Rewind(context.Background(), v.ID, second, true, true)
	if err != nil || n != 2 {
		t.Fatalf("Rewind = %d, %v", n, err)
	}
	if got := h.adapter.rewinds; !slices.Equal(got, []string{"second\nwith more|1"}) {
		t.Errorf("the dialog was asked for %q, want the prompt with one later like it", got)
	}
	proc, _ := h.process(v.ID)
	if in := string(proc.Input()); !strings.HasSuffix(in, "<open><rewind second\nwith more>") {
		t.Errorf("typed %q", in)
	}
	if len(h.trees.restored) != 1 || !strings.HasSuffix(h.trees.restored[0], " "+then) {
		t.Errorf("restored %q, want to %s", h.trees.restored, then)
	}
	list := h.events(v.ID, kindRewound)
	want := fmt.Sprintf(`{"conversation":true,"files":true,"files_changed":2,"to_seq":%d}`, second)
	if len(list) != 1 || string(list[0].Payload) != want {
		t.Fatalf("rewound = %s, want %s", list[0].Payload, want)
	}
	// What was taken back is gone, and the files of the rewind can be undone.
	_, _, err = h.s.Rewind(context.Background(), v.ID, third, true, false)
	runCode(t, err, "failed_precondition")
	if _, _, err := h.s.Rewind(context.Background(), v.ID, list[0].Seq, false, true); err != nil {
		t.Errorf("undo: %v", err)
	}
	_, _, err = h.s.Rewind(context.Background(), v.ID, list[0].Seq, true, true)
	runCode(t, err, "invalid_argument")
}

func TestF39_5_7_rewindRefusesAndChangesNothing(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("refuse")
	seq := h.turn(v.ID, "first")
	nothing := func(what string) {
		t.Helper()
		if len(h.trees.restored) != 0 || len(h.events(v.ID, kindRewound)) != 0 {
			t.Errorf("%s: something was changed", what)
		}
	}
	h.trees.refuse = precondition("rebased")
	_, _, err := h.s.Rewind(context.Background(), v.ID, seq, true, true)
	runCode(t, err, "failed_precondition")
	nothing("files that cannot go back")
	if len(h.adapter.rewinds) != 0 {
		t.Error("the conversation was touched although the files cannot go back")
	}
	h.trees.refuse, h.adapter.rewindErr = nil, errDialog
	_, _, err = h.s.Rewind(context.Background(), v.ID, seq, true, true)
	runCode(t, err, "failed_precondition")
	nothing("another menu")
	proc, _ := h.process(v.ID)
	if !strings.HasSuffix(string(proc.Input()), "<leave>") {
		t.Error("the menu was not closed")
	}
	h.adapter.rewindErr = nil
	_, _, err = h.s.Rewind(context.Background(), v.ID, 9999, true, true)
	runCode(t, err, "not_found")
	h.hook(v.ID, promptEvent("working"))
	_, _, err = h.s.Rewind(context.Background(), v.ID, seq, true, true)
	runCode(t, err, "failed_precondition")
	nothing("a running turn")
}

func TestF39_aRewindSurvivesANewStartOfTheAgent(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("settle")
	h.turn(v.ID, "first")
	second := h.turn(v.ID, "second")
	if _, _, err := h.s.Rewind(context.Background(), v.ID, second, true, false); err != nil {
		t.Fatal(err)
	}
	model := "opus"
	if _, _, err := h.s.Configure(context.Background(), v.ID, Change{Model: &model}); err != nil {
		t.Fatal(err)
	}
	h.until("the rewind in the new process", func() bool {
		proc, _ := h.process(v.ID)
		return strings.Contains(string(proc.Input()), "<rewind second>")
	})
	if got := h.adapter.rewinds; !slices.Equal(got, []string{"second|0", "second|0"}) {
		t.Errorf("dialogs %q", got)
	}
	// After the next prompt the agent keeps the conversation itself.
	r := h.s.currentRun(v.ID)
	<-r.ready
	h.turn(v.ID, "another way")
	model = "haiku"
	if _, _, err := h.s.Configure(context.Background(), v.ID, Change{Model: &model}); err != nil {
		t.Fatal(err)
	}
	<-h.s.currentRun(v.ID).ready
	if len(h.adapter.rewinds) != 2 {
		t.Errorf("the conversation was taken back again: %q", h.adapter.rewinds)
	}
}

func TestF39_3_forkCopiesTheSession(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("original")
	_, err := h.s.Fork(context.Background(), v.ID, nil, "early", "", "")
	runCode(t, err, "failed_precondition")
	h.turn(v.ID, "first")
	second := h.turn(v.ID, "second")
	h.reports = true

	c, err := h.s.Fork(context.Background(), v.ID, nil, "copy", "try redis", "Asha's phone")
	if err != nil {
		t.Fatal(err)
	}
	h.waitState(c.ID, StateWorking)
	if a := h.argv(c.ID); a != "--fork "+c.ID+" "+v.ID {
		t.Errorf("the copy runs with %q", a)
	}
	if c.ForkedFrom != v.ID || !c.Isolated || h.get(c.ID).Workdir == h.get(v.ID).Workdir {
		t.Errorf("the copy is %+v", h.get(c.ID))
	}
	first := h.events(c.ID, kindForked)
	if len(first) != 1 || first[0].Seq != 1 || !strings.Contains(string(first[0].Payload), `"name":"original"`) {
		t.Errorf("the first event is %+v", first)
	}
	if len(h.adapter.rewinds) != 0 {
		t.Errorf("a copy of the present was taken back: %q", h.adapter.rewinds)
	}

	before, err := h.s.Fork(context.Background(), v.ID, &second, "from before", "", "")
	if err != nil {
		t.Fatal(err)
	}
	h.waitState(before.ID, StateAwaitingInput)
	if got := h.adapter.rewinds; !slices.Equal(got, []string{"second|0"}) {
		t.Errorf("dialogs %q", got)
	}
	if want := h.trees.kept[second]; !slices.Contains(h.trees.copies, want) {
		t.Errorf("copied from %q, want %s among them", h.trees.copies, want)
	}
	if h.get(v.ID).State != StateAwaitingInput || len(h.events(v.ID, "user_prompt")) != 2 {
		t.Error("the original changed")
	}
}

func TestF13_aSessionWithoutAPromptIsStartedAgain(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("empty")
	proc, _ := h.process(v.ID)
	proc.Exit(9)
	h.waitState(v.ID, StateFailed)
	if _, err := h.s.Resume(context.Background(), v.ID); err != nil {
		t.Fatal(err)
	}
	// The real agent answers "No conversation found" to a resume here.
	if a := h.argv(v.ID); a != "--session-id "+v.ID {
		t.Errorf("the agent was started with %q", a)
	}
}

// restarted parks the live sessions and resumes them, as an update of the daemon does.
func (h *runHarness) restarted() {
	h.t.Helper()
	if _, err := h.s.Park(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	h.s.ResumeParked()
}

func TestF39_4_aTurnGoesOnAfterARestart(t *testing.T) {
	on := true
	h := newRunHarness(t, func(c *Config) {
		c.Settings = func(string, *slog.Logger) project.Settings { return project.Settings{ContinueAfterRestart: on} }
	})
	h.reports = true
	v := h.settled2("goes on")
	idle := h.settled2("idle")
	h.turn(idle.ID, "done")
	h.hook(v.ID, promptEvent("long work"))
	automatic := func() int {
		n := 0
		for _, e := range h.events(v.ID, "user_prompt") {
			if strings.Contains(string(e.Payload), "The server restarted") {
				n++
			}
		}
		return n
	}
	for i := 1; i <= maxContinued; i++ {
		h.restarted()
		h.until("the turn to go on", func() bool { return automatic() == i && h.get(v.ID).State == StateWorking })
	}
	h.restarted()
	h.waitState(v.ID, StateAwaitingInput)
	time.Sleep(50 * time.Millisecond)
	if n := automatic(); n != maxContinued {
		t.Errorf("continued %d times in a row, want at most %d", n, maxContinued)
	}
	for _, e := range h.events(idle.ID, "user_prompt") {
		if strings.Contains(string(e.Payload), "The server restarted") {
			t.Error("a session that waited for input was sent on")
		}
	}
	// A turn that ends by itself starts the count again; the project can switch it off.
	h.hook(v.ID, oneEvent("turn_finished", `{}`))
	h.hook(v.ID, promptEvent("more work"))
	on = false
	h.restarted()
	h.waitState(v.ID, StateAwaitingInput)
	time.Sleep(50 * time.Millisecond)
	if n := automatic(); n != maxContinued {
		t.Error("the turn went on although the project does not want it")
	}
}

// settled2 is settled for a stub agent that goes on reporting.
func (h *runHarness) settled2(name string) Session {
	h.t.Helper()
	return h.idle(name)
}

func TestF40_2_reviewIsOnePrompt(t *testing.T) {
	got := reviewPrompt(" Two things. ", []ReviewComment{
		{Path: "src/a.go", Side: "new", Line: 3, EndLine: 4, Excerpt: "x := 1\ny := 2\n", Text: "Name these."},
		{Path: "b`\n.md", Side: "old", Line: 7, EndLine: 7, Excerpt: "```go", Text: "Why is this gone?"},
	})
	want := "Review of your changes. Address every comment below.\n\nTwo things.\n\n" +
		"1. `src/a.go`, lines 3 to 4:\n```\nx := 1\ny := 2\n```\nName these.\n\n" +
		"2. `b??.md`, line 7 before your change:\n````\n```go\n````\nWhy is this gone?"
	if got != want {
		t.Errorf("the prompt is\n%s\nwant\n%s", got, want)
	}
	h := newRunHarness(t)
	h.reports = true
	v := h.idle("review")
	if _, err := h.s.Review(context.Background(), v.ID, "", nil, ""); err == nil {
		t.Error("an empty review was sent")
	}
	_, err := h.s.Review(context.Background(), v.ID, "", []ReviewComment{{Path: "a", Line: 5, EndLine: 4, Text: "x"}}, "")
	runCode(t, err, "invalid_argument")
}

func TestF19_aLandingSessionTakesNoPrompt(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("landing")
	seq := h.turn(v.ID, "first")
	insert := func(id, state string) {
		if _, err := h.s.cfg.DB.Exec(`INSERT INTO landings (id, project_id, session_id, mode, state, created_at, updated_at)
			VALUES (?, ?, ?, 'queue', ?, ?, ?)`, id, storeProject, v.ID, state, time.Now().UnixMilli(), time.Now().UnixMilli()+1000); err != nil {
			t.Fatal(err)
		}
	}
	insert("01A", "checking")
	runCode(t, h.s.notLanding(context.Background(), v.ID), "failed_precondition")
	_, _, err := h.s.Rewind(context.Background(), v.ID, seq, true, false)
	runCode(t, err, "failed_precondition")
	if _, err := h.s.cfg.DB.Exec(`UPDATE landings SET state = 'landed'`); err != nil {
		t.Fatal(err)
	}
	_, _, err = h.s.Rewind(context.Background(), v.ID, seq, false, true)
	runCode(t, err, "failed_precondition")
	if _, _, err := h.s.Rewind(context.Background(), v.ID, seq, true, false); err != nil {
		t.Errorf("the conversation alone: %v", err)
	}
}

// waitsFor makes Ask answer with behavior once release is closed.
func (a *intakeApprovals) waitsFor(behavior, state string) (asked, release chan struct{}) {
	asked, release = make(chan struct{}, 1), make(chan struct{})
	a.mu.Lock()
	defer a.mu.Unlock()
	a.answer = func(_ context.Context, card *ApprovalCard, _ agent.ApprovalRequest) (agent.Decision, error) {
		asked <- struct{}{}
		<-release
		card.State = state
		return agent.Decision{Behavior: behavior}, nil
	}
	return asked, release
}

func TestF13_anAgentThatAsksFirstWaitsForItsMember(t *testing.T) {
	for _, c := range []struct {
		name, behavior, state string
		want                  State
		typed                 string
	}{
		{"yes", decisionAllow, approvalAllowed, StateWorking, "<open><yes>a task\r"},
		{"no", decisionDeny, approvalDenied, StateFailed, ""},
	} {
		asked := &intakeApprovals{}
		h := newRunHarness(t, asked.use)
		h.silent, h.adapter.asks = true, true
		arrived, release := asked.waitsFor(c.behavior, c.state)
		v := h.start(runRequest(storeProject, "asks "+c.name, "a task"))
		<-arrived
		h.waitState(v.ID, StateAwaitingApproval)
		proc, _ := h.process(v.ID)
		if in := string(proc.Input()); in != "" {
			t.Fatalf("%s: %q was typed before the answer", c.name, in)
		}
		if n := len(h.events(v.ID, "approval_requested")); n != 1 {
			t.Fatalf("%s: %d approvals", c.name, n)
		}
		close(release)
		if c.want == StateWorking {
			h.until("the answer", func() bool { return strings.HasSuffix(string(proc.Input()), "<yes>") })
			h.s.agentStarted(v.ID)
			h.until("the prompt", func() bool { return strings.HasPrefix(string(proc.Input()), c.typed) })
		}
		got := h.waitState(v.ID, c.want)
		if c.want == StateFailed && got.EndReason != "not trusted" {
			t.Errorf("the end reason is %q", got.EndReason)
		}
		if r := h.resolved(v.ID); r.State != c.state {
			t.Errorf("%s: the card says %q", c.name, r.State)
		}
	}
}

func TestF13_theFirstQuestionCanBeAnsweredInTheTerminal(t *testing.T) {
	asked := &intakeApprovals{}
	h := newRunHarness(t, asked.use)
	h.silent, h.adapter.asks = true, true
	arrived, release := asked.waitsFor(decisionTerminal, approvalDeferred)
	v := h.start(runRequest(storeProject, "terminal", "a task"))
	<-arrived
	close(release)
	proc, _ := h.process(v.ID)
	time.Sleep(50 * time.Millisecond)
	if in := string(proc.Input()); in != "" {
		t.Fatalf("%q was typed while the question stands", in)
	}
	h.s.agentStarted(v.ID)
	h.until("the prompt", func() bool { return strings.HasPrefix(string(proc.Input()), "a task\r") })
}

// The very first start on a new machine takes long. A prompt typed meanwhile would land in the
// question whether the folder is trusted, where Enter says no.
func TestF13_aSlowFirstStartGetsNoPromptEarly(t *testing.T) {
	clk := clock.NewFake(time.UnixMilli(1_765_000_000_000))
	h := newRunHarness(t, func(c *Config) { c.Clock = clk })
	h.silent = true
	v := h.start(runRequest(storeProject, "slow", "a task"))
	h.until("the agent", func() bool { return h.fake.Count() == 1 && clk.Pending() > 0 })
	proc, _ := h.process(v.ID)
	clk.Advance(startWait - time.Second)
	time.Sleep(50 * time.Millisecond)
	if in := string(proc.Input()); in != "" {
		t.Fatalf("%q was typed before the agent had started", in)
	}
	h.s.agentStarted(v.ID)
	h.until("the prompt", func() bool { return strings.HasPrefix(string(proc.Input()), "a task\r") })
}

func TestF13_nothingIsTypedIntoAnUnknownQuestion(t *testing.T) {
	asked := &intakeApprovals{}
	clk := clock.NewFake(time.UnixMilli(1_765_000_000_000))
	h := newRunHarness(t, asked.use, func(c *Config) { c.Clock = clk })
	h.silent, h.adapter.asks, h.adapter.unknown = true, true, true
	v := h.start(runRequest(storeProject, "unknown", "a task"))
	h.until("the agent", func() bool { return h.fake.Count() == 1 && clk.Pending() > 0 })
	proc, _ := h.process(v.ID)
	h.until("the question is seen", func() bool { return h.adapter.looked.Load() > 0 })
	time.Sleep(50 * time.Millisecond)
	clk.Advance(10 * startWait)
	time.Sleep(50 * time.Millisecond)
	if in := string(proc.Input()); in != "" {
		t.Fatalf("%q was typed into the question", in)
	}
	if n := len(h.events(v.ID, "approval_requested")); n != 0 {
		t.Errorf("%d approvals for a question that only the terminal can answer", n)
	}
	h.s.agentStarted(v.ID)
	h.until("the prompt", func() bool { return strings.HasPrefix(string(proc.Input()), "a task\r") })
}

// A new installation shows several screens before it starts. The ones that only change how its
// terminal looks are answered at once, the others by the member, and no prompt lands in one.
func TestF13_theQuestionsOfANewAgentComeOneAfterAnother(t *testing.T) {
	asked := &intakeApprovals{}
	clk := clock.NewFake(time.UnixMilli(1_765_000_000_000))
	h := newRunHarness(t, asked.use, func(c *Config) { c.Clock = clk })
	h.silent, h.adapter.asks = true, true
	h.adapter.first.Store(&agent.StartQuestion{Tool: "Text style", Accept: runDialog{line: "<style>"}, Plain: true})
	arrived, release := asked.waitsFor(decisionAllow, approvalAllowed)
	v := h.start(runRequest(storeProject, "new", "a task"))
	h.until("the agent", func() bool { return h.fake.Count() == 1 })
	proc, _ := h.process(v.ID)
	tick := func(what string, ok func() bool) {
		t.Helper()
		h.until(what, func() bool { clk.Advance(dialogQuiet); return ok() })
	}
	tick("the style", func() bool { return strings.HasSuffix(string(proc.Input()), "<style>") })
	if n := len(h.events(v.ID, "approval_requested")); n != 0 {
		t.Fatalf("the member was asked about the style")
	}
	h.adapter.first.Store(nil)
	if err := proc.Output([]byte("next screen")); err != nil {
		t.Fatal(err)
	}
	<-arrived
	clk.Advance(10 * startWait)
	time.Sleep(50 * time.Millisecond)
	if in := string(proc.Input()); strings.Contains(in, "task") || strings.Contains(in, "<yes>") {
		t.Fatalf("%q was typed before the answer", in)
	}
	close(release)
	tick("the answer", func() bool { return strings.HasSuffix(string(proc.Input()), "<yes>") })
	h.s.agentStarted(v.ID)
	h.until("the prompt", func() bool { return strings.Contains(string(proc.Input()), "<yes>a task\r") })
}
