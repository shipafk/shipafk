//go:build agent

package claudecode

// Questions c and d: is MessageDisplay good enough for live text, and what does the agent
// print to the terminal. The tests record what they see. They fail only when the session
// did not do what was needed to see it. No message holds a prompt, an answer, a file's
// content or the screen: only counts, sizes, names and ids.

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	displayTurnTimeout  = 5 * time.Minute
	displayFinalWait    = 10 * time.Second // for pieces that arrive after Stop
	displaySettle       = 2 * time.Second  // for repeated pieces that arrive last
	displayPromptQuiet  = 2 * time.Second  // the permission prompt has been drawn
	displayPromptLimit  = 20 * time.Second
	displayStreamWait   = 30 * time.Second // for the first piece of a turn
	displayResizeWindow = 3 * time.Second  // output looked at after each resize
)

// displayPiece is one MessageDisplay event.
type displayPiece struct {
	TurnID    string `json:"turn_id"`
	MessageID string `json:"message_id"`
	Index     *int   `json:"index"`
	Final     bool   `json:"final"`
	Delta     string `json:"delta"`

	at time.Time
}

// displayMessage is what arrived under one message id.
type displayMessage struct {
	id     string
	pieces map[int]string // by index; the first arrival is kept
	high   int
	finals int
}

func (m *displayMessage) text() string {
	var b strings.Builder
	for _, i := range slices.Sorted(maps.Keys(m.pieces)) {
		b.WriteString(m.pieces[i])
	}
	return b.String()
}

// displayTurn is what one turn showed.
type displayTurn struct {
	messages []*displayMessage // in the order their first piece arrived
	pieces   []displayPiece    // in the order they were recorded
	tools    []hookCall        // PreToolUse
	stopText string
	stopAt   time.Time

	missing, repeated, reordered, noFinal, extraFinal, malformed, afterStop int
	longestGap, longestGapInMessage                                         time.Duration
	permissions                                                             int
	promptSeen                                                              bool // the agent's edit prompt was on the screen
}

// displayFinishTurn waits for the Stop of the turn after the first stops ones. The rig's
// hooks leave permission to the agent, so it accepts each prompt the agent shows with
// Enter. It returns the Stop call and what it saw of the prompts.
func displayFinishTurn(r *rig, t *testing.T, stops, permissions, failures int) (stop hookCall, asked int, promptSeen bool) {
	t.Helper()
	offset := len(r.screen())
	deadline := time.Now().Add(displayTurnTimeout)
	for {
		ended := r.hasExited()
		if calls := r.hooks("Stop"); len(calls) > stops {
			return calls[stops], asked, promptSeen
		}
		if len(r.hooks("StopFailure")) > failures {
			t.Fatalf("the turn ended in StopFailure; arrived: %s", r.arrived())
		}
		if len(r.hooks("PermissionRequest")) > permissions+asked {
			r.waitQuiet(displayPromptQuiet, displayPromptLimit)
			promptSeen = promptSeen || strings.Contains(plain(r.screen()[offset:]), "Doyouwant")
			r.keys([]byte("\r"))
			asked++
			continue
		}
		if ended {
			t.Fatalf("the agent ended during the turn; arrived: %s", r.arrived())
		}
		if time.Now().After(deadline) {
			t.Fatalf("no Stop within %s; arrived: %s", displayTurnTimeout, r.arrived())
		}
		time.Sleep(rigPoll)
	}
}

// displayRun submits text and returns what the turn showed.
func displayRun(r *rig, t *testing.T, text string) displayTurn {
	t.Helper()
	stops, permissions := len(r.hooks("Stop")), len(r.hooks("PermissionRequest"))
	failures := len(r.hooks("StopFailure"))
	before, toolsBefore := len(r.hooks("MessageDisplay")), len(r.hooks("PreToolUse"))

	r.prompt(text)
	stop, asked, promptSeen := displayFinishTurn(r, t, stops, permissions, failures)

	deadline := time.Now().Add(displayFinalWait)
	for time.Now().Before(deadline) && !displayAllFinal(r.hooks("MessageDisplay")[before:]) {
		time.Sleep(rigPoll)
	}
	time.Sleep(displaySettle)

	turn := displayCollect(r.hooks("MessageDisplay")[before:], stop)
	turn.tools = r.hooks("PreToolUse")[toolsBefore:]
	turn.permissions, turn.promptSeen = asked, promptSeen
	return turn
}

// displayAllFinal reports that there is a piece and that every message has its final one.
func displayAllFinal(calls []hookCall) bool {
	final := map[string]bool{}
	for _, c := range calls {
		var p displayPiece
		if json.Unmarshal(c.Event, &p) == nil {
			final[p.MessageID] = final[p.MessageID] || p.Final
		}
	}
	for _, done := range final {
		if !done {
			return false
		}
	}
	return len(final) > 0
}

func displayCollect(calls []hookCall, stop hookCall) displayTurn {
	var turn displayTurn
	var event struct {
		Text string `json:"last_assistant_message"`
	}
	if json.Unmarshal(stop.Event, &event) == nil {
		turn.stopText = event.Text
	}
	turn.stopAt = stop.Time

	byID := map[string]*displayMessage{}
	var previous displayPiece
	for _, c := range calls {
		var p displayPiece
		if err := json.Unmarshal(c.Event, &p); err != nil || p.MessageID == "" || p.Index == nil || *p.Index < 0 {
			turn.malformed++
			continue
		}
		p.at = c.Time
		if len(turn.pieces) > 0 {
			gap := p.at.Sub(previous.at)
			turn.longestGap = max(turn.longestGap, gap)
			if p.MessageID == previous.MessageID {
				turn.longestGapInMessage = max(turn.longestGapInMessage, gap)
			}
		}
		previous = p
		turn.pieces = append(turn.pieces, p)
		if p.at.After(turn.stopAt) {
			turn.afterStop++
		}

		m := byID[p.MessageID]
		if m == nil {
			m = &displayMessage{id: p.MessageID, pieces: map[int]string{}, high: -1}
			byID[p.MessageID] = m
			turn.messages = append(turn.messages, m)
		}
		i := *p.Index
		if _, seen := m.pieces[i]; seen {
			turn.repeated++
			continue
		}
		if i < m.high {
			turn.reordered++
		}
		m.high = max(m.high, i)
		m.pieces[i] = p.Delta
		if p.Final {
			m.finals++
		}
	}
	for _, m := range turn.messages {
		turn.missing += m.high + 1 - len(m.pieces)
		switch {
		case m.finals == 0:
			turn.noFinal++
		case m.finals > 1:
			turn.extraFinal++
		}
	}
	return turn
}

// label names the message with this id m1, m2 and so on, in order of arrival.
func (turn displayTurn) label(id string) string {
	i := slices.IndexFunc(turn.messages, func(m *displayMessage) bool { return m.id == id })
	return fmt.Sprintf("m%d", i+1)
}

// compare says how the joined pieces relate to the text that Stop carried.
func (turn displayTurn) compare() string {
	if len(turn.pieces) == 0 {
		return "no pieces"
	}
	if turn.stopText == "" {
		return "Stop had no last_assistant_message"
	}
	last := turn.messages[len(turn.messages)-1]
	var all strings.Builder
	for _, m := range turn.messages {
		if m.text() == turn.stopText {
			return "equal to " + turn.label(m.id)
		}
		all.WriteString(m.text())
	}
	trimmed := strings.TrimSpace(turn.stopText)
	for _, m := range turn.messages {
		if strings.TrimSpace(m.text()) == trimmed {
			return "equal to " + turn.label(m.id) + " apart from outer white space"
		}
	}
	if strings.TrimSpace(all.String()) == trimmed {
		return "equal to all messages joined"
	}
	got := last.text()
	same := 0
	for same < len(got) && same < len(turn.stopText) && got[same] == turn.stopText[same] {
		same++
	}
	return fmt.Sprintf("different: last message %d bytes, Stop %d bytes, first %d equal", len(got), len(turn.stopText), same)
}

func (turn displayTurn) summary() string {
	return fmt.Sprintf("events=%d messages=%d missing=%d repeated=%d reordered=%d without_final=%d "+
		"extra_final=%d malformed=%d after_stop=%d longest_gap_ms=%d longest_gap_in_message_ms=%d; text %s",
		len(turn.pieces), len(turn.messages), turn.missing, turn.repeated, turn.reordered, turn.noFinal,
		turn.extraFinal, turn.malformed, turn.afterStop, turn.longestGap.Milliseconds(),
		turn.longestGapInMessage.Milliseconds(), turn.compare())
}

// sequence lists pieces and tool calls in the order of their hooks, for example
// "m1x3 Read m2x2".
func (turn displayTurn) sequence() string {
	type step struct {
		at   time.Time
		name string
	}
	var steps []step
	for _, p := range turn.pieces {
		steps = append(steps, step{p.at, turn.label(p.MessageID)})
	}
	for _, c := range turn.tools {
		steps = append(steps, step{c.Time, displayToolName(c)})
	}
	slices.SortStableFunc(steps, func(a, b step) int { return a.at.Compare(b.at) })
	var out []string
	for i := 0; i < len(steps); {
		n := 1
		for i+n < len(steps) && steps[i+n].name == steps[i].name {
			n++
		}
		if n > 1 {
			out = append(out, fmt.Sprintf("%sx%d", steps[i].name, n))
		} else {
			out = append(out, steps[i].name)
		}
		i += n
	}
	return strings.Join(out, " ")
}

// turnIDs is the number of different turn_id values among the pieces.
func (turn displayTurn) turnIDs() int {
	ids := map[string]bool{}
	for _, p := range turn.pieces {
		ids[p.TurnID] = true
	}
	return len(ids)
}

func displayToolName(c hookCall) string {
	var event struct {
		Tool string `json:"tool_name"`
	}
	if json.Unmarshal(c.Event, &event) != nil || event.Tool == "" {
		return "unknown-tool"
	}
	return event.Tool
}

func (turn displayTurn) toolCount(name string) int {
	n := 0
	for _, c := range turn.tools {
		if displayToolName(c) == name {
			n++
		}
	}
	return n
}

// displayNeverFired records the answer "MessageDisplay does not fire" and reports whether
// it is the case.
func displayNeverFired(t *testing.T, item string, turn displayTurn) bool {
	t.Helper()
	if len(turn.pieces) > 0 || turn.malformed > 0 {
		return false
	}
	t.Logf("RESULT: q09 c %s: MessageDisplay never fired; Stop text %d bytes", item, len(turn.stopText))
	return true
}

// displayLogKeys logs the field names of the first event, never a value.
func displayLogKeys(r *rig, t *testing.T) {
	t.Helper()
	calls := r.hooks("MessageDisplay")
	if len(calls) == 0 {
		return
	}
	var event map[string]json.RawMessage
	if err := json.Unmarshal(calls[0].Event, &event); err != nil {
		t.Log("the first MessageDisplay event is not a JSON object")
		return
	}
	t.Logf("MessageDisplay fields: %s", strings.Join(slices.Sorted(maps.Keys(event)), " "))
}

func displayWriteFile(r *rig, t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestQ09_c_orderAndCompleteness(t *testing.T) {
	r := newRig(t, nil)
	turn := displayRun(r, t, "Without using any tool, write an answer of about 600 words about how a "+
		"suspension bridge carries its load. Use several paragraphs and one bulleted list.")
	if displayNeverFired(t, "order", turn) {
		return
	}
	displayLogKeys(r, t)
	words := len(strings.Fields(turn.stopText))
	t.Logf("RESULT: q09 c order: words=%d %s", words, turn.summary())
	if words < 300 {
		t.Error("the answer was too short to say anything about a long one: run the test again")
	}
}

func TestQ09_c_toolsBeforeAnswer(t *testing.T) {
	r := newRig(t, nil)
	displayWriteFile(r, t, "first.txt", "The library opens at nine and closes at five.\n")
	displayWriteFile(r, t, "second.txt", "The museum opens at ten and closes at six.\n")
	turn := displayRun(r, t, "Read first.txt and second.txt with your file reading tool. Write nothing "+
		"before you have read both. Then answer in about 150 words: how do the opening hours differ?")
	if displayNeverFired(t, "tools first", turn) {
		return
	}
	reads := turn.toolCount("Read")
	t.Logf("RESULT: q09 c tools first: reads=%d order=[%s] %s", reads, turn.sequence(), turn.summary())
	if reads < 2 {
		t.Error("the agent did not read both files, so this case was not measured: run the test again")
	}
}

func TestQ09_c_severalMessages(t *testing.T) {
	r := newRig(t, nil)
	displayWriteFile(r, t, "notes.txt", "Water the plants on Friday.\n")
	turn := displayRun(r, t, "Do three things in this order. First write two sentences that say what "+
		"you are about to do. Then read notes.txt with your file reading tool. Then write two more "+
		"sentences that say what you found.")
	if displayNeverFired(t, "several messages", turn) {
		return
	}
	var sizes []string
	for _, m := range turn.messages {
		sizes = append(sizes, fmt.Sprintf("%s=%s pieces=%d bytes=%d", turn.label(m.id), m.id, len(m.pieces), len(m.text())))
	}
	t.Logf("messages: %s", strings.Join(sizes, "; "))
	t.Logf("RESULT: q09 c several messages: order=[%s] message_ids=%d turn_ids=%d %s",
		turn.sequence(), len(turn.messages), turn.turnIDs(), turn.summary())
	if turn.toolCount("Read") == 0 {
		t.Error("the agent ran no read, so this case was not measured: run the test again")
	}
}

func TestQ09_d_recordScreen(t *testing.T) {
	for _, size := range []struct{ cols, rows int }{{120, 40}, {48, 30}} {
		name := fmt.Sprintf("%dx%d", size.cols, size.rows)
		t.Run(name, func(t *testing.T) { displayRecord(t, name, size.cols, size.rows) })
	}
}

// displayRecord runs one session and keeps every byte its terminal printed. The file is
// for the person who replays it: it may show the account name, so it stays out of the
// test output and of any repository.
func displayRecord(t *testing.T, name string, cols, rows int) {
	r := newRig(t, nil, withSize(cols, rows))
	path := filepath.Join(os.TempDir(), "q09-screen-"+runtime.GOOS+"-"+name+".bin")
	// Deferred, so that a session that fails halfway still leaves what it printed.
	defer func() {
		data := r.screen()
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Errorf("write the recording: %v", err)
			return
		}
		t.Logf("recording: %s (%d bytes)", path, len(data))
	}()

	const file = "colours.txt"
	displayWriteFile(r, t, file, "red\ngreen\nblue\nyellow\n")
	edit := displayRun(r, t, "In colours.txt replace the word green with the word purple, using your "+
		"file editing tool. Change nothing else.")
	content, err := os.ReadFile(filepath.Join(r.dir, file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	edited := strings.Contains(string(content), "purple")

	long := displayRun(r, t, "Without using any tool, write the numbers from 1 to 200, one on each "+
		"line, each followed by the word item. Put the list in a code block and write nothing else.")
	r.waitQuiet(displayPromptQuiet, displayPromptLimit)
	lines := strings.Count(long.stopText, "\n") + 1

	t.Logf("RESULT: q09 d record %s: path=%s permission_prompts=%d prompt_text_seen=%t file_edited=%t scroll_lines=%d",
		name, path, edit.permissions, edit.promptSeen, edited, lines)
	if edit.permissions == 0 || !edited {
		t.Error("the recording lacks the permission prompt or the diff: run the test again")
	}
	if lines < 150 {
		t.Error("the recording lacks a long scroll: run the test again")
	}
}

func TestQ09_d_resizeRedraw(t *testing.T) {
	const marker = "q09marker"
	r := newRig(t, nil)
	stops, failures := len(r.hooks("Stop")), len(r.hooks("StopFailure"))
	r.prompt(marker + ": without using any tool, write about 1200 words on the history of map making.")
	r.waitHook("UserPromptSubmit", displayStreamWait)

	// Resize while text streams; without MessageDisplay, after the wait.
	deadline := time.Now().Add(displayStreamWait)
	for time.Now().Before(deadline) && len(r.hooks("MessageDisplay")) == 0 && len(r.hooks("Stop")) == stops {
		time.Sleep(rigPoll)
	}

	var seen []string
	duringTurn := 0
	// Neither size is the starting one, so a rule of the new width can only be new.
	for _, size := range []struct{ cols, rows int }{{72, 30}, {100, 35}} {
		running := len(r.hooks("Stop")) == stops
		if running {
			duringTurn++
		}
		offset := len(r.screen())
		r.resize(size.cols, size.rows)
		time.Sleep(displayResizeWindow)
		out := r.screen()[offset:]
		seen = append(seen, fmt.Sprintf("%dx%d during_turn=%t bytes=%d clear_screen=%t cursor_home=%t "+
			"longest_rule=%d prompt_reprinted=%t",
			size.cols, size.rows, running, len(out),
			strings.Contains(out, "\x1b[2J") || strings.Contains(out, "\x1b[3J"),
			strings.Contains(out, "\x1b[H"),
			displayLongestRule(out), strings.Contains(plain(out), marker)))
	}
	displayFinishTurn(r, t, stops, len(r.hooks("PermissionRequest")), failures)

	// longest_rule equal to the new width, or the prompt printed again, means a redraw.
	// Under ConPTY the console itself may repaint too.
	t.Logf("RESULT: q09 d resize: %s", strings.Join(seen, "; "))
	if duringTurn < 2 {
		t.Error("the turn ended before both resizes: run the test again")
	}
}

// displayLongestRule is the length of the longest horizontal line drawn in out. Colour
// changes do not break a line; every other escape sequence does.
func displayLongestRule(out string) int {
	text := escapes.ReplaceAllStringFunc(out, func(s string) string {
		if strings.HasPrefix(s, "\x1b[") && strings.HasSuffix(s, "m") {
			return ""
		}
		return "\n"
	})
	longest, run := 0, 0
	for _, c := range text {
		if c != '─' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	return longest
}
