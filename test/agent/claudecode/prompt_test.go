//go:build agent

package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
)

// Q-09 b asks whether a pasted prompt is submitted the same way on every system, and f
// whether an image named by path is read. Every test logs one RESULT line, also when it
// fails. No line holds prompt text, an answer or the screen.

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"

	pasteSubmitTimeout = time.Minute
	pasteTurnTimeout   = 3 * time.Minute
	pasteRunTimeout    = 20 * time.Second // for one run of the timing check
	pasteStable        = 3 * time.Second  // no new hook for this long: nothing more follows
	pasteTimingRuns    = 10

	pasteAllow = `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow"}}}`
)

// pasteInterruptSince is the first version taken to know the Interrupt hook. An older one
// opens a warning dialog for an event name it does not know.
var pasteInterruptSince = []int{2, 1, 335}

// pasteMarks are the tags the agent puts around a longer pasted text.
var pasteMarks = regexp.MustCompile(`</?pasted_content[^>]*>`)

// The agent reports a pasted prompt with small changes: marks around a longer text, spaces
// for a tab, a letter and its combining accent joined. The owner decided on 24 December 2026
// (Q-09 b) that a prompt counts as the one that was sent when pasteKey is equal for both.
func TestQ09_b_BracketedPaste(t *testing.T) {
	var twelve []string
	twelve = append(twelve, "Reply with the word ok and use no tools.")
	for i := 2; i <= 12; i++ {
		twelve = append(twelve, fmt.Sprintf("This is line %d of 12.", i))
	}
	long := "Reply with the word ok and use no tools. Ignore the filler: "
	for i := 0; len(long) < 20000; i++ {
		long += "filler" + strconv.Itoa(i) + " "
	}
	long = long[:19999] + "."

	cases := []struct{ name, text string }{
		{"one line", "Reply with the word ok and use no tools."},
		{"twelve lines", strings.Join(twelve, "\n")},
		{"tab and quotes", "Reply with ok.\tAfter a tab: \"double\", 'single', `back` and a \\ backslash."},
		// The last word holds a combining accent, so that a normalised text differs.
		{"emoji and accents", "Reply with ok. café naïve Zürich 🚀 👩‍💻 cafe\u0301"},
		{"20000 characters", long},
	}

	var results []string
	defer func() {
		t.Logf("RESULT Q-09b paste on %s: %s", runtime.GOOS, strings.Join(results, "; "))
	}()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			result := "not submitted, or the turn did not end"
			defer func() { results = append(results, c.name+": "+result) }()

			r := newRig(t, nil)
			r.prompt(c.text)
			r.waitHook("UserPromptSubmit", pasteSubmitTimeout)
			r.waitHook("Stop", pasteTurnTimeout)
			pasteSettle(r, pasteTurnTimeout)

			calls := r.hooks("UserPromptSubmit")
			got := pasteText(t, calls[0])
			diff := pasteDiff(c.text, got)
			same := pasteKey(c.text) == pasteKey(got)
			result = fmt.Sprintf("%d submission(s), recognized: %t, difference: %s", len(calls), same, diff)
			if len(calls) != 1 {
				t.Errorf("got %d UserPromptSubmit hooks, want 1", len(calls))
			}
			if !same {
				t.Errorf("the submitted text cannot be recognized as the pasted one: %s", diff)
			}
		})
	}
}

func TestQ09_b_ReturnTiming(t *testing.T) {
	gaps := []time.Duration{0, 50 * time.Millisecond, 250 * time.Millisecond}
	var results []string
	defer func() {
		t.Logf("RESULT Q-09b return timing on %s: %s", runtime.GOOS, strings.Join(results, "; "))
	}()

	for _, gap := range gaps {
		t.Run(gap.String(), func(t *testing.T) {
			good, runs := 0, 0
			defer func() {
				verdict := "not reliable"
				if good == pasteTimingRuns {
					verdict = "reliable"
				}
				results = append(results, fmt.Sprintf("return after %s: %d of %d runs, %s", gap, good, runs, verdict))
			}()

			var r *rig
			for run := 1; run <= pasteTimingRuns; run++ {
				if r == nil {
					r = newRig(t, nil)
				}
				text := fmt.Sprintf("Run %d: reply with the word ok and use no tools.", run)
				before, ended := len(r.hooks("UserPromptSubmit")), pasteEnded(r)

				r.keys([]byte(pasteStart + text + pasteEnd))
				if gap > 0 {
					time.Sleep(gap)
				}
				r.keys([]byte("\r"))
				runs++

				if !pasteWait(r, pasteRunTimeout, func() bool { return len(r.hooks("UserPromptSubmit")) > before }) {
					// The input box may still hold the text: the next run gets a new agent.
					r.close()
					r = nil
					continue
				}
				if !pasteWait(r, pasteTurnTimeout, func() bool { return pasteEnded(r) > ended }) {
					t.Fatalf("run %d: the turn did not end within %s", run, pasteTurnTimeout)
				}
				pasteSettle(r, pasteTurnTimeout)
				calls := r.hooks("UserPromptSubmit")[before:]
				if len(calls) == 1 && pasteText(t, calls[0]) == text {
					good++
				}
			}
			// The rig and the other checks wait this long, so it has to hold.
			if gap == pasteGap && good != pasteTimingRuns {
				t.Errorf("return after %s submitted the prompt as pasted in %d of %d runs", gap, good, runs)
			}
		})
	}
}

func TestQ09_b_SubmitWhileBusy(t *testing.T) {
	const hold = 25 * time.Second
	result := "the first turn never reached a tool"
	defer func() { t.Logf("RESULT Q-09b second prompt while busy on %s: %s", runtime.GOOS, result) }()

	// The held PreToolUse hook keeps the first turn running for a known time.
	r := newRig(t, map[string]hookReply{
		"PreToolUse":        {wait: hold},
		"PermissionRequest": {output: pasteAllow},
	})
	r.prompt("Read the file README.md, then reply with the word done.")
	r.waitHook("UserPromptSubmit", pasteSubmitTimeout)
	tool := r.waitHook("PreToolUse", pasteTurnTimeout)
	time.Sleep(2 * time.Second)

	const second = "Then also reply with the word again. Use no tools."
	sent := time.Now()
	r.prompt(second)
	result = "no second UserPromptSubmit"
	if !pasteWait(r, pasteTurnTimeout, func() bool { return len(r.hooks("UserPromptSubmit")) > 1 }) {
		t.Fatalf("the second prompt was not submitted within %s; arrived: %s", pasteTurnTimeout, r.arrived())
	}
	if !pasteWait(r, pasteTurnTimeout, func() bool { return pasteEnded(r) > 0 }) {
		t.Fatalf("no turn ended within %s; arrived: %s", pasteTurnTimeout, r.arrived())
	}
	pasteSettle(r, pasteTurnTimeout)

	calls := r.hooks("UserPromptSubmit")
	at := calls[1].Time
	stops := r.hooks("Stop")
	when := "after the tool returned, inside the first turn"
	switch {
	case at.Before(tool.Time.Add(hold)):
		when = "at once, while the tool still ran"
	case len(stops) > 0 && stops[0].Time.Before(at):
		when = "after the first turn ended"
	}
	diff := pasteDiff(second, pasteText(t, calls[1]))
	result = fmt.Sprintf("submitted %s, %s after the return, %d Stop hook(s), %d submission(s) in all, difference: %s",
		when, at.Sub(sent).Round(100*time.Millisecond), len(stops), len(calls), diff)
	if len(calls) != 2 {
		t.Errorf("got %d UserPromptSubmit hooks, want 2", len(calls))
	}
	if diff != "none" {
		t.Errorf("the second prompt differs from the pasted one: %s", diff)
	}
}

func TestQ09_b_Interrupt(t *testing.T) {
	const (
		hold    = 30 * time.Second
		observe = 75 * time.Second // long enough for a late idle notification
	)
	registered := pasteRegisterInterrupt(t)

	var results []string
	defer func() {
		t.Logf("RESULT Q-09b one ESC on %s (Interrupt hook registered: %t): %s",
			runtime.GOOS, registered, strings.Join(results, "; "))
	}()

	cases := []struct {
		name, text string
		tool       bool
	}{
		{"while writing", "Write the numbers from 1 to 3000, one per line. Use no tools.", false},
		{"while a tool runs", "Read the file README.md, then reply with the word done.", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			result := "ESC was not sent"
			defer func() { results = append(results, c.name+": "+result) }()

			hooks := map[string]hookReply{"PermissionRequest": {output: pasteAllow}}
			if c.tool {
				hooks["PreToolUse"] = hookReply{wait: hold}
			}
			r := newRig(t, hooks)
			r.prompt(c.text)
			r.waitHook("UserPromptSubmit", pasteSubmitTimeout)
			if c.tool {
				r.waitHook("PreToolUse", pasteTurnTimeout)
				time.Sleep(2 * time.Second)
			} else {
				time.Sleep(5 * time.Second)
			}
			if pasteEnded(r) > 0 {
				t.Fatal("the turn ended before ESC was sent")
			}

			before := len(pasteCalls(r))
			sent := time.Now()
			r.keys([]byte("\x1b"))
			time.Sleep(observe)

			var after []string
			for _, call := range pasteCalls(r)[before:] {
				var event struct {
					NotificationType string `json:"notification_type"`
					IsInterrupt      bool   `json:"is_interrupt"`
				}
				if err := json.Unmarshal(call.Event, &event); err != nil {
					t.Fatalf("a %s event cannot be decoded", call.Name)
				}
				name := call.Name
				if event.NotificationType != "" {
					name += "(" + event.NotificationType + ")"
				}
				if event.IsInterrupt {
					name += "(is_interrupt)"
				}
				after = append(after, name+" +"+call.Time.Sub(sent).Round(100*time.Millisecond).String())
			}
			result = "no hook followed"
			if len(after) > 0 {
				result = "followed by " + strings.Join(after, ", ")
			}
			if r.hasExited() {
				t.Error("one ESC ended the agent")
			}
		})
	}
}

func TestQ09_f_ImageByPath(t *testing.T) {
	result := "the probe image is missing or wrong"
	defer func() { t.Logf("RESULT Q-09f image by path on %s: %s", runtime.GOOS, result) }()

	data, err := os.ReadFile(filepath.Join("testdata", "probe.png"))
	if err != nil {
		t.Fatalf("read the probe image: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("testdata/probe.png is not a valid PNG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 32 || b.Dy() != 32 {
		t.Fatalf("testdata/probe.png is %d by %d, want 32 by 32", b.Dx(), b.Dy())
	}
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			if red, green, blue, _ := img.At(x, y).RGBA(); red < 0xc000 || green > 0x4000 || blue > 0x4000 {
				t.Fatalf("testdata/probe.png is not plain red at %d,%d", x, y)
			}
		}
	}

	result = "no answer"
	r := newRig(t, map[string]hookReply{"PermissionRequest": {output: pasteAllow}})
	// A copy inside the agent's folder, so that no permission question is in the way.
	path := filepath.Join(r.dir, "probe.png")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("copy the probe image: %v", err)
	}
	r.prompt("What is the main colour of the image at " + path + " ? Answer with one word.")
	submitted := r.waitHook("UserPromptSubmit", pasteSubmitTimeout)
	stop := r.waitHook("Stop", pasteTurnTimeout)

	var tools []string
	read := false
	for _, call := range r.hooks("PreToolUse") {
		var event struct {
			ToolName  string         `json:"tool_name"`
			ToolInput map[string]any `json:"tool_input"`
		}
		if err := json.Unmarshal(call.Event, &event); err != nil {
			t.Fatal("a PreToolUse event cannot be decoded")
		}
		tools = append(tools, event.ToolName)
		if file, ok := event.ToolInput["file_path"].(string); ok && event.ToolName == "Read" && pasteSamePath(file, path) {
			read = true
		}
	}

	var prompt struct {
		Prompt      string `json:"prompt"`
		Attachments []struct {
			Type string `json:"type"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(submitted.Event, &prompt); err != nil {
		t.Fatal("the UserPromptSubmit event cannot be decoded")
	}
	var attached []string
	for _, a := range prompt.Attachments {
		attached = append(attached, a.Type)
	}

	var answer struct {
		Message string `json:"last_assistant_message"`
	}
	if err := json.Unmarshal(stop.Event, &answer); err != nil {
		t.Fatal("the Stop event cannot be decoded")
	}
	red := regexp.MustCompile(`(?i)\bred\b`).MatchString(answer.Message)

	result = fmt.Sprintf("Read of the path in PreToolUse: %t, tools used: [%s], path kept in the prompt: %t, attachments: [%s], answer says red: %t",
		read, strings.Join(tools, " "), strings.Contains(prompt.Prompt, path), strings.Join(attached, " "), red)
	if !red {
		t.Error("the answer does not say red")
	}
}

func TestQ09_b_EscapeText(t *testing.T) {
	const head = "Reply with the word ok and use no tools. HEAD"
	const tail = "TAIL reply with the word ok and use no tools."
	cases := []struct{ name, between string }{
		{"sequence inside a line", pasteEnd},
		// A return right after the sequence shows whether text can submit itself.
		{"sequence before a return", pasteEnd + "\r"},
	}

	var results []string
	defer func() {
		t.Logf("RESULT Q-09b end-paste sequence in the text on %s: %s", runtime.GOOS, strings.Join(results, "; "))
	}()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			result := "the check did not finish"
			defer func() { results = append(results, c.name+": "+result) }()

			text := head + c.between + tail
			r := newRig(t, nil)
			r.prompt(text)
			if !pasteWait(r, pasteSubmitTimeout, func() bool { return len(r.hooks("UserPromptSubmit")) > 0 }) {
				result = "nothing was submitted"
				if r.hasExited() {
					t.Fatal("the agent ended")
				}
				return
			}
			if !pasteWait(r, pasteTurnTimeout, func() bool { return pasteEnded(r) > 0 }) {
				t.Fatalf("no turn ended within %s; arrived: %s", pasteTurnTimeout, r.arrived())
			}
			pasteSettle(r, pasteTurnTimeout)

			var got []string
			for _, call := range r.hooks("UserPromptSubmit") {
				s := pasteText(t, call)
				got = append(got, fmt.Sprintf("%d bytes (whole text: %t, has HEAD: %t, has TAIL: %t, has ESC: %t)",
					len(s), s == text, strings.Contains(s, "HEAD"), strings.Contains(s, "TAIL"), strings.Contains(s, "\x1b")))
			}
			result = fmt.Sprintf("%d submission(s) of %d pasted bytes: %s", len(got), len(text), strings.Join(got, ", "))
			if r.hasExited() {
				t.Error("the agent ended")
			}
		})
	}
}

// pasteText returns the prompt of a UserPromptSubmit call.
func pasteText(t testing.TB, call hookCall) string {
	t.Helper()
	var event struct {
		Prompt *string `json:"prompt"`
	}
	if err := json.Unmarshal(call.Event, &event); err != nil || event.Prompt == nil {
		t.Fatal("a UserPromptSubmit event has no prompt text")
	}
	return *event.Prompt
}

// pasteKey is what stays the same when the agent changes a pasted text: without the marks,
// its ASCII letters and digits, except a letter that carries a combining accent.
func pasteKey(text string) string {
	runes := []rune(pasteMarks.ReplaceAllString(text, ""))
	var key strings.Builder
	for i, c := range runes {
		if c > unicode.MaxASCII || !unicode.IsLetter(c) && !unicode.IsDigit(c) {
			continue
		}
		if i+1 < len(runes) && unicode.Is(unicode.Mn, runes[i+1]) {
			continue
		}
		key.WriteRune(c)
	}
	return key.String()
}

// pasteDiff says how got differs from want without quoting either; "none" when equal.
func pasteDiff(want, got string) string {
	if got == want {
		return "none"
	}
	first := 0
	for first < len(want) && first < len(got) && want[first] == got[first] {
		first++
	}
	notes := []string{fmt.Sprintf("want %d bytes, got %d, first difference at byte %d", len(want), len(got), first)}
	lines := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(got)
	if lines == want {
		notes = append(notes, "only the line breaks differ")
	}
	if strings.Contains(got, "<pasted_content") {
		notes = append(notes, "has pasted_content marks")
	}
	if strings.Contains(got, "[Pasted text") {
		notes = append(notes, "has a paste placeholder")
	}
	if strings.Contains(lines, want) {
		notes = append(notes, "the whole text is inside it")
	}
	if strings.TrimSpace(got) == strings.TrimSpace(want) {
		notes = append(notes, "only outer white space differs")
	}
	if strings.Contains(want, "\t") && !strings.Contains(got, "\t") {
		notes = append(notes, "the tab is gone")
	}
	return strings.Join(notes, ", ")
}

func pasteCalls(r *rig) []hookCall {
	r.t.Helper()
	calls, err := readCalls(r.records)
	if err != nil {
		r.t.Fatalf("read the hook records: %v", err)
	}
	return calls
}

// pasteEnded counts the turns that have ended. A turn that failed, for example at a usage
// limit, stops the test: its result would say nothing about pasting.
func pasteEnded(r *rig) int {
	r.t.Helper()
	if len(r.hooks("StopFailure")) > 0 {
		r.t.Fatal("a turn failed (StopFailure): check the plan's usage and the network, then run again")
	}
	return len(r.hooks("Stop"))
}

// pasteWait polls done until it holds, the agent ends or timeout passes.
func pasteWait(r *rig, timeout time.Duration, done func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		ended := r.hasExited() // read first, so that a last hook is not missed
		if done() {
			return true
		}
		if ended || time.Now().After(deadline) {
			return false
		}
		time.Sleep(rigPoll)
	}
}

// pasteSettle returns when every submitted turn had time to end and no hook has arrived for
// pasteStable, or after limit.
func pasteSettle(r *rig, limit time.Duration) {
	r.t.Helper()
	seen, since := -1, time.Now()
	pasteWait(r, limit, func() bool {
		calls := pasteCalls(r)
		if len(calls) != seen {
			seen, since = len(calls), time.Now()
			return false
		}
		// A turn is open while the last of these events is a submission.
		open := false
		for _, c := range calls {
			switch c.Name {
			case "UserPromptSubmit":
				open = true
			case "Stop", "StopFailure":
				open = false
			}
		}
		return !open && time.Since(since) >= pasteStable
	})
}

// pasteRegisterInterrupt adds the Interrupt hook to the events the rig registers, for this
// test only, when the installed agent knows it.
func pasteRegisterInterrupt(t *testing.T) bool {
	t.Helper()
	claude := requireClaude(t)
	ctx, cancel := context.WithTimeout(t.Context(), cliTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, claude, "--version").Output()
	if err != nil {
		t.Fatal("`claude --version` failed: repair or reinstall Claude Code and run the tests again")
	}
	var version []int
	if m := versionNumber.FindStringSubmatch(string(out)); m != nil {
		for _, part := range m[1:] {
			n, err := strconv.Atoi(part)
			if err != nil {
				t.Fatal("the agent's version cannot be read")
			}
			version = append(version, n)
		}
	}
	if slices.Compare(version, pasteInterruptSince) < 0 {
		return false
	}
	saved := hookEvents
	hookEvents = append(slices.Clone(saved), "Interrupt")
	t.Cleanup(func() { hookEvents = saved })
	return true
}

func pasteSamePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
