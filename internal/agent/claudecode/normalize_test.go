package claudecode

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/protocol"
)

func kindSchemas(t *testing.T) *jsonschema.Set {
	t.Helper()
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		t.Fatal(err)
	}
	set, err := jsonschema.Load(sub)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// normalize runs one event, checks every payload against its schema and returns the
// kinds. A failure never prints a payload.
func normalize(t *testing.T, set *jsonschema.Set, name string, raw []byte) ([]string, []agent.Event, *agent.ApprovalRequest) {
	t.Helper()
	events, req, err := New(Options{}).Normalize(agent.HookEvent{Name: name, Raw: raw})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
		if err := set.Validate(e.Kind+".payload", e.Payload); err != nil {
			t.Errorf("%s: %s payload: %v", name, e.Kind, err)
		}
	}
	return kinds, events, req
}

func payloadMap(t *testing.T, e agent.Event) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(e.Payload, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestF14_NormalizeRecordedEvents(t *testing.T) {
	set := kindSchemas(t)
	for name, want := range map[string][]string{
		"SessionStart":       {"session_started"},
		"SessionEnd":         nil,
		"UserPromptSubmit":   {"user_prompt"},
		"MessageDisplay":     {"assistant_delta"},
		"PreToolUse":         {"tool_started"},
		"PostToolUse":        {"tool_finished"},
		"PostToolUseFailure": {"tool_failed"},
		"PermissionRequest":  nil,
		"Notification":       {"needs_input"},
		"Stop":               {"assistant_message", "turn_finished"},
		"StopFailure":        {"turn_failed"},
		"SubagentStart":      {"subagent_started"},
		"SubagentStop":       nil, // one of the agent's own, without a type
		"PreCompact":         {"user_prompt"},
		"PostCompact":        {"compacted", "turn_finished"},
		"CwdChanged":         {"cwd_changed"},
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		kinds, _, req := normalize(t, set, name, raw)
		if !slices.Equal(kinds, want) {
			t.Errorf("%s: kinds %v, want %v", name, kinds, want)
		}
		if (req != nil) != (name == "PermissionRequest") {
			t.Errorf("%s: approval request present: %v", name, req != nil)
		}
	}
}

func TestF14_NormalizeInterruptAndStopWithoutMessage(t *testing.T) {
	set := kindSchemas(t)
	for _, name := range []string{"Interrupt", "Stop"} {
		kinds, _, _ := normalize(t, set, name, []byte(`{"source":"user","reason":"x"}`))
		if !slices.Equal(kinds, []string{"turn_finished"}) {
			t.Errorf("%s: kinds %v", name, kinds)
		}
	}
}

func TestF14_NormalizeKeepsTheEndOfANamedSubagent(t *testing.T) {
	kinds, _, _ := normalize(t, kindSchemas(t), "SubagentStop", []byte(`{"agent_type":"Explore"}`))
	if !slices.Equal(kinds, []string{"subagent_finished"}) {
		t.Errorf("kinds %v", kinds)
	}
}

// The number of background tasks of a Stop goes with turn_finished, and nothing else of a
// task leaves the adapter.
func TestF32_NormalizeCountsBackgroundTasks(t *testing.T) {
	const secret = "background-command-text-9931"
	task := `{"id":"t","type":"shell","command":"` + secret + `","description":"` + secret + `"}`
	set := kindSchemas(t)
	for _, c := range []struct {
		name, event, raw string
		want             int // -1: not reported
	}{
		{"absent", "Stop", `{}`, -1},
		{"null", "Stop", `{"background_tasks":null}`, -1},
		{"empty", "Stop", `{"background_tasks":[]}`, 0},
		{"two tasks", "Stop", `{"last_assistant_message":"ready","background_tasks":[` + task + `,` + task + `]}`, 2},
		{"interrupt", "Interrupt", `{"background_tasks":[` + task + `]}`, -1},
		{"stop failure", "StopFailure", `{"error":"rate_limit","background_tasks":[` + task + `]}`, -1},
	} {
		_, events, _ := normalize(t, set, c.event, []byte(c.raw))
		if len(events) == 0 {
			t.Fatalf("%s: no events", c.name)
		}
		for i, e := range events {
			if strings.Contains(string(e.Payload), secret) {
				t.Errorf("%s: task text left the adapter", c.name)
			}
			if i < len(events)-1 && e.Background != nil {
				t.Errorf("%s: a count on %s", c.name, e.Kind)
			}
		}
		got := -1
		if n := events[len(events)-1].Background; n != nil {
			got = *n
		}
		if got != c.want {
			t.Errorf("%s: count %d, want %d", c.name, got, c.want)
		}
	}
}

func TestF15_NormalizePermissionRequest(t *testing.T) {
	raw := []byte(`{"tool_name":"Bash","tool_input":{"command":"npm test"},"permission_suggestions":[
		{"type":"addRules","behavior":"allow","destination":"session","rules":[{"toolName":"Bash","ruleContent":"npm test"}]},
		{"type":"addRules","behavior":"deny","destination":"session","rules":[{"toolName":"Bash"}]},
		{"type":"addDirectories","directories":["/work/other"],"destination":"localSettings"},
		{"type":"setMode","mode":"acceptEdits","destination":"projectSettings"},
		{"type":"setMode","mode":"bypassPermissions","destination":"session"},
		{"type":"addRules","behavior":"allow","destination":"cliArg","rules":[{"toolName":"Bash"}]},
		{"type":"addRules","behavior":"allow","destination":"userSettings","rules":[{"toolName":"WebFetch","ruleContent":"domain:example.com"},{"toolName":"Read"}]},
		{"type":"somethingNew","destination":"session"}]}`)
	_, events, req := normalize(t, kindSchemas(t), "PermissionRequest", raw)
	if len(events) != 0 || req == nil {
		t.Fatalf("events %d, request present %v", len(events), req != nil)
	}
	if req.Tool != "Bash" || string(req.Input) != `{"command":"npm test"}` {
		t.Error("tool or raw input changed")
	}
	want := []agent.Suggestion{
		{Label: "Always allow: npm test for this session", Index: 0},
		{Label: "Allow access to /work/other in this project, only for you", Index: 2},
		{Label: "Accept all edits in this project, for everyone", Index: 3},
		{Label: "Always allow: WebFetch(domain:example.com), Read in all your projects", Index: 6},
	}
	// The agent's own object goes back when a member picks a suggestion.
	var sent struct {
		Suggestions []json.RawMessage `json:"permission_suggestions"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	for i := range want {
		want[i].Raw = sent.Suggestions[want[i].Index]
	}
	if !reflect.DeepEqual(req.Suggestions, want) {
		t.Errorf("suggestions %+v", req.Suggestions)
	}
}

func TestF15_NormalizeQuestions(t *testing.T) {
	set := kindSchemas(t)
	read := func(tool, input string) *agent.ApprovalRequest {
		t.Helper()
		_, events, req := normalize(t, set, "PermissionRequest", []byte(`{"tool_name":"`+tool+`","tool_input":`+input+`}`))
		if len(events) != 0 || req == nil {
			t.Fatalf("%d events, request present %v", len(events), req != nil)
		}
		if string(req.Input) != input {
			t.Error("the raw input changed")
		}
		return req
	}
	const two = `{"questions":[` +
		`{"question":"Which color?","header":"Color","options":[{"label":"Amber","description":"warm"},{"label":"Teal"}],"multiSelect":false},` +
		`{"question":"Which sizes?","options":[{"label":"S"},{"label":"M"},{"label":"L"}],"multiSelect":true}]}`
	want := []agent.Question{
		{Text: "Which color?", Options: []string{"Amber", "Teal"}},
		{Text: "Which sizes?", Options: []string{"S", "M", "L"}, Multiple: true},
	}
	if got := read(questionTool, two).Questions; !reflect.DeepEqual(got, want) {
		t.Errorf("questions %+v, want %+v", got, want)
	}
	if got := read("Bash", two).Questions; got != nil {
		t.Errorf("another tool has questions %+v", got)
	}
	// What cannot be answered for certain is left to the agent's own prompt.
	for name, input := range map[string]string{
		"no questions":      `{}`,
		"an empty list":     `{"questions":[]}`,
		"not a list":        `{"questions":"Which color?"}`,
		"no text":           `{"questions":[{"options":[{"label":"Amber"}]}]}`,
		"no options":        `{"questions":[{"question":"Which color?","options":[]}]}`,
		"an unnamed option": `{"questions":[{"question":"Which color?","options":[{"label":"Amber"},{"description":"x"}]}]}`,
		"the same question": `{"questions":[{"question":"Which?","options":[{"label":"A"}]},{"question":"Which?","options":[{"label":"B"}]}]}`,
	} {
		if got := read(questionTool, input).Questions; got != nil {
			t.Errorf("%s: questions %+v, want none", name, got)
		}
	}
}

func TestF14_NormalizeNotifications(t *testing.T) {
	set := kindSchemas(t)
	for kind, terminalOnly := range map[string]bool{"idle_prompt": false, "agent_needs_input": false, "elicitation_dialog": true} {
		_, events, _ := normalize(t, set, "Notification", []byte(`{"notification_type":"`+kind+`","message":"m"}`))
		if len(events) != 1 {
			t.Fatalf("%s: %d events", kind, len(events))
		}
		p := payloadMap(t, events[0])
		if p["reason"] != kind || p["terminal_only"] != terminalOnly {
			t.Errorf("%s: reason or terminal_only wrong", kind)
		}
	}
	for _, kind := range []string{"permission_prompt", "auth_success", "something_new"} {
		if kinds, _, _ := normalize(t, set, "Notification", []byte(`{"notification_type":"`+kind+`"}`)); kinds != nil {
			t.Errorf("%s: kinds %v", kind, kinds)
		}
	}
}

func TestF14_NormalizeRemovesPasteMarks(t *testing.T) {
	set := kindSchemas(t)
	for in, want := range map[string]string{
		"<pasted_content id=\"a1\">\none\ntwo\n</pasted_content id=\"a1\">": "one\ntwo",
		"\n\n<pasted_content id=\"a1\">\none\n</pasted_content>\n":          "one",
		"keep </pasted_content> as typed":                                   "keep </pasted_content> as typed",
		"plain\ntext\n":                                                     "plain\ntext\n",
	} {
		_, events, _ := normalize(t, set, "UserPromptSubmit", marshal(t, map[string]any{"prompt": in}))
		if len(events) != 1 || payloadMap(t, events[0])["text"] != want {
			t.Errorf("paste marks: wrong text for a case of %d bytes", len(in))
		}
	}
}

type diffPayload struct {
	Summary map[string]int `json:"summary"`
	Output  *string        `json:"output"`
	Diff    *fileDiff      `json:"diff"`
}

func finished(t *testing.T, set *jsonschema.Set, tool string, input, response map[string]any) diffPayload {
	t.Helper()
	raw := marshal(t, map[string]any{"tool_use_id": "toolu_1", "tool_name": tool, "tool_input": input, "tool_response": response, "duration_ms": 7})
	_, events, _ := normalize(t, set, "PostToolUse", raw)
	if len(events) != 1 {
		t.Fatalf("%d events", len(events))
	}
	var p diffPayload
	if err := json.Unmarshal(events[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// changed returns the added and removed lines, sorted: a block of equal lines may be
// placed differently by two correct diffs.
func changed(d *fileDiff) []string {
	var out []string
	if d == nil {
		return out
	}
	for _, h := range d.Hunks {
		for _, l := range h.Lines {
			if l.T != " " {
				out = append(out, l.T+l.S)
			}
		}
	}
	slices.Sort(out)
	return out
}

// gitDiff returns the hunk headers and the sorted changed lines git reports.
func gitDiff(t *testing.T, before, after string) (headers, lines []string) {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"before": before, "after": after} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("git", "-c", "core.autocrlf=false", "-c", "diff.algorithm=myers",
		"diff", "--no-index", "--no-color", "--no-ext-diff", "--no-textconv", "-U3", "before", "after")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) { // 1: the files differ
		t.Fatal(err)
	}
	inHunk := false
	for _, l := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(l, "@@ "):
			inHunk = true
			end := strings.Index(l[3:], " @@")
			headers = append(headers, l[:3+end+3])
		case inHunk && (strings.HasPrefix(l, "+") || strings.HasPrefix(l, "-")):
			lines = append(lines, l)
		}
	}
	slices.Sort(lines)
	return headers, lines
}

func TestF14_B_marksOfPicturesAreCountedAndTakenOut(t *testing.T) {
	set := kindSchemas(t)
	for in, want := range map[string]struct {
		pictures int
		bare     string
	}{
		"look at this":                   {0, ""},
		"[Image #1] look at this":        {1, " look at this"},
		"[Image #1] and [Image #12]":     {2, " and "},
		"[Image one] is not such a mark": {0, ""},
	} {
		_, events, _ := normalize(t, set, "UserPromptSubmit", marshal(t, map[string]any{"prompt": in}))
		if len(events) != 1 {
			t.Fatalf("%d events", len(events))
		}
		if got := events[0]; got.Pictures != want.pictures || got.Bare != want.bare {
			t.Errorf("%q: %d pictures and %q, want %d and %q", in, got.Pictures, got.Bare, want.pictures, want.bare)
		}
		if !strings.Contains(string(events[0].Payload), in) {
			t.Errorf("%q: the event does not hold the text as reported", in)
		}
	}
}

func TestF14_1_EditDiffMatchesGit(t *testing.T) {
	set := kindSchemas(t)
	var long []string
	for i := range 40 {
		long = append(long, "line "+strings.Repeat("x", i+1))
	}
	base := strings.Join(long, "\n") + "\n"
	far := strings.Replace(strings.Replace(base, long[4]+"\n", "changed\n", 1), long[30]+"\n", long[30]+"\nadded\n", 1)
	near := strings.Replace(strings.Replace(base, long[10]+"\n", "", 1), long[17]+"\n", "changed\n", 1)

	for name, c := range map[string]struct{ before, after string }{
		"one word":          {"scratch", "sample"},
		"two hunks":         {base, far},
		"one merged hunk":   {base, near},
		"first line":        {base, "new\n" + base},
		"last line":         {base, base + "new\n"},
		"no final newline":  {"a\nb", "a\nb\nc"},
		"everything gone":   {"a\nb\n", ""},
		"from nothing":      {"", "a\nb\n"},
		"mixed block":       {"a\nb\nc\nd\ne\n", "a\nc\nB\nd\nE\n"},
		"carriage returns":  {"a\r\nb\r\n", "a\r\nc\r\n"},
		"repeated brackets": {"{\n}\n", "{\n}\n{\n}\n"},
	} {
		headers, want := gitDiff(t, c.before, c.after)
		p := finished(t, set, "Edit",
			map[string]any{"file_path": "/work/repo/f", "old_string": c.before, "new_string": c.after}, map[string]any{})
		if p.Diff == nil {
			t.Errorf("%s: no diff", name)
			continue
		}
		if got := changed(p.Diff); !slices.Equal(got, want) {
			t.Errorf("%s: %d changed lines, git has %d, or they differ", name, len(got), len(want))
		}
		var got []string
		for _, h := range p.Diff.Hunks {
			got = append(got, h.Header)
		}
		if name != "repeated brackets" && !slices.Equal(got, headers) {
			t.Errorf("%s: headers %v, git has %v", name, got, headers)
		}
		added, removed := 0, 0
		for _, l := range want {
			if l[0] == '+' {
				added++
			} else {
				removed++
			}
		}
		if p.Summary["lines_added"] != added || p.Summary["lines_removed"] != removed {
			t.Errorf("%s: summary %v", name, p.Summary)
		}
	}
}

func TestF14_NormalizeEditsOnTheWholeFile(t *testing.T) {
	set := kindSchemas(t)
	original := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nsix\n"

	p := finished(t, set, "Edit",
		map[string]any{"file_path": "/f", "old_string": "six", "new_string": "SIX", "replace_all": true},
		map[string]any{"originalFile": original})
	headers, want := gitDiff(t, original, strings.ReplaceAll(original, "six", "SIX"))
	if p.Diff == nil || !slices.Equal(changed(p.Diff), want) || len(p.Diff.Hunks) != len(headers) || p.Diff.Hunks[0].Header != headers[0] {
		t.Error("replace_all: diff differs from git")
	}

	p = finished(t, set, "MultiEdit",
		map[string]any{"file_path": "/f", "edits": []map[string]any{
			{"old_string": "one", "new_string": "ONE"},
			{"old_string": "ONE\ntwo", "new_string": "ONE\nTWO"},
		}},
		map[string]any{"originalFile": original})
	if !slices.Equal(changed(p.Diff), []string{"+ONE", "+TWO", "-one", "-two"}) {
		t.Error("MultiEdit: edits were not applied in order")
	}

	// Without the whole file every edit is its own hunk.
	p = finished(t, set, "MultiEdit",
		map[string]any{"file_path": "/f", "edits": []map[string]any{
			{"old_string": "a", "new_string": "b"}, {"old_string": "c", "new_string": "d"},
		}}, map[string]any{})
	if p.Diff == nil || len(p.Diff.Hunks) != 2 {
		t.Error("MultiEdit without the file: want two hunks")
	}
}

func TestF14_NormalizeWrite(t *testing.T) {
	set := kindSchemas(t)
	input := map[string]any{"file_path": "/f", "content": "a\nc\n"}

	p := finished(t, set, "Write", input, map[string]any{"type": "create", "originalFile": nil})
	if !slices.Equal(changed(p.Diff), []string{"+a", "+c"}) || p.Diff.Hunks[0].Header != "@@ -0,0 +1,2 @@" {
		t.Error("new file: wrong diff")
	}
	p = finished(t, set, "Write", input, map[string]any{"type": "update", "originalFile": "a\nb\n"})
	if !slices.Equal(changed(p.Diff), []string{"+c", "-b"}) {
		t.Error("overwrite: wrong diff")
	}
	if p = finished(t, set, "Write", input, map[string]any{"type": "update"}); p.Diff != nil {
		t.Error("overwrite without the old text: want no diff")
	}
}

func TestF14_NormalizeBashOutput(t *testing.T) {
	set := kindSchemas(t)
	p := finished(t, set, "Bash", map[string]any{"command": "c"}, map[string]any{"stdout": "out", "stderr": "err"})
	if p.Output == nil || *p.Output != "out\nerr" || p.Diff != nil {
		t.Error("output not joined")
	}
	if p = finished(t, set, "Bash", map[string]any{"command": "c"}, map[string]any{"stdout": ""}); p.Output != nil {
		t.Error("empty output: want null")
	}
	// A result that is not an object is tolerated.
	raw := []byte(`{"tool_use_id":"t","tool_name":"mcp__x__y","tool_response":"plain","new_field":{"a":1}}`)
	if kinds, _, _ := normalize(t, set, "PostToolUse", raw); !slices.Equal(kinds, []string{"tool_finished"}) {
		t.Errorf("kinds %v", kinds)
	}
}

func TestF14_NormalizeUnknownEvent(t *testing.T) {
	for _, raw := range []string{`{"a":1}`, `not json`, ``} {
		events, req, err := New(Options{}).Normalize(agent.HookEvent{Name: "SomethingNew", Raw: []byte(raw)})
		if events != nil || req != nil || err != nil {
			t.Errorf("unknown event: events %d, request %v, error %v", len(events), req != nil, err)
		}
	}
}

func TestF14_NormalizeMissingFields(t *testing.T) {
	const secret = "do-not-repeat-me"
	for _, c := range []struct{ name, raw, field string }{
		{"SessionStart", `{}`, "source"},
		{"UserPromptSubmit", `{"other":"` + secret + `"}`, "prompt"},
		{"MessageDisplay", `{"message_id":"m","index":0,"delta":"` + secret + `"}`, "final"},
		{"PreToolUse", `{"tool_use_id":"t","tool_name":"Bash","tool_input":"` + secret + `"}`, "tool_input"},
		{"PostToolUse", `{"tool_name":"Bash"}`, "tool_use_id"},
		{"PostToolUseFailure", `{"tool_use_id":"t"}`, "error"},
		{"PermissionRequest", `{"tool_input":{"command":"` + secret + `"}}`, "tool_name"},
		{"Notification", `{"message":"` + secret + `"}`, "notification_type"},
		{"Notification", `{"notification_type":"idle_prompt"}`, "message"},
		{"StopFailure", `{}`, "error"},
		{"SubagentStart", `{}`, "agent_type"},
		{"SubagentStop", `{}`, "agent_type"},
		{"CwdChanged", `{}`, "cwd"},
	} {
		events, req, err := New(Options{}).Normalize(agent.HookEvent{Name: c.name, Raw: []byte(c.raw)})
		if err == nil || events != nil || req != nil {
			t.Errorf("%s without %s: want only an error", c.name, c.field)
			continue
		}
		if !strings.Contains(err.Error(), `"`+c.field+`"`) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error must name %s and no content", c.name, c.field)
		}
	}
	_, _, err := New(Options{}).Normalize(agent.HookEvent{Name: "Stop", Raw: []byte(`{"x":` + secret)})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Error("broken JSON: want an error without content")
	}
}
