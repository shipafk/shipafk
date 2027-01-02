package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/ctl"
)

// fakeDaemon answers the calls of the commands and keeps them.
type fakeDaemon struct {
	calls   []string // "method params"
	answers map[string]any
	errs    map[string]error
}

func (f *fakeDaemon) run(command func(*console, []string) int, in string, args ...string) (out, errOut string, code int) {
	var o, e bytes.Buffer
	c := &console{in: strings.NewReader(in), out: &o, err: &e}
	c.ask = func(method string, params, result any) error {
		b, _ := json.Marshal(params)
		if method == "local.call" {
			var p struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			_ = json.Unmarshal(b, &p)
			method, b = p.Method, p.Params
		}
		f.calls = append(f.calls, method+" "+string(b))
		if err := f.errs[method]; err != nil {
			return err
		}
		if a, ok := f.answers[method]; ok && result != nil {
			raw, _ := json.Marshal(a)
			return json.Unmarshal(raw, result)
		}
		return nil
	}
	code = command(c, args)
	return o.String(), e.String(), code
}

func (f *fakeDaemon) called(method string) map[string]any {
	for _, c := range f.calls {
		if p, ok := strings.CutPrefix(c, method+" "); ok {
			var m map[string]any
			_ = json.Unmarshal([]byte(p), &m)
			return m
		}
	}
	return nil
}

func ref() map[string]any {
	return map[string]any{"id": "id-1", "project_id": "p-1", "name": "fix login", "state": "awaiting_input", "isolated": true}
}

func TestF41_1_newStartsInTheProjectOfTheFolder(t *testing.T) {
	f := &fakeDaemon{answers: map[string]any{"local.project": map[string]string{"id": "p-1"}, "session.start": map[string]any{"session": map[string]any{"id": "id-1", "name": "fix the login test"}}}}
	// Flags may come after the prompt.
	out, errOut, code := f.run(sessionNew, "", "fix the login test", "--plan", "--model", "opus", "--effort", "high")
	if code != 0 || errOut != "" || !strings.Contains(out, "attach 'fix the login test'") {
		t.Fatalf("exit %d, %q, %q", code, out, errOut)
	}
	b, _ := json.Marshal(f.called("session.start"))
	want := `{"base_branch":null,"effort":"high","isolated":true,"model":"opus","name":"fix the login test","permission_mode":"plan","project_id":"p-1","prompt":"fix the login test"}`
	if string(b) != want {
		t.Errorf("session.start %s\nwant %s", b, want)
	}
	for _, two := range [][]string{{"--plan", "--accept-edits"}, {"--plan", "--auto"}, {"--accept-edits", "--auto"}} {
		if _, _, code := f.run(sessionNew, "", append([]string{"x"}, two...)...); code != 2 {
			t.Errorf("%v: exit %d", two, code)
		}
	}
	f = &fakeDaemon{answers: f.answers}
	if _, _, code := f.run(sessionNew, "", "x", "--auto"); code != 0 || f.called("session.start")["permission_mode"] != "auto" {
		t.Errorf("--auto: exit %d, %v", code, f.called("session.start"))
	}
}

func TestF41_newAsksBeforeItAddsAFolder(t *testing.T) {
	missing := &ctl.Error{Code: "not_found", Message: "no"}
	f := &fakeDaemon{errs: map[string]error{"local.project": missing}}
	if _, errOut, code := f.run(sessionNew, "n\n", "do it"); code != 1 || f.called("project.create") != nil || !strings.Contains(errOut, "Nothing was started") {
		t.Errorf("after no: exit %d, %q, %q", code, errOut, f.calls)
	}
	f = &fakeDaemon{errs: map[string]error{"local.project": missing}, answers: map[string]any{
		"project.create": map[string]any{"project": map[string]string{"id": "p-2"}}, "session.start": map[string]any{"session": map[string]string{"id": "i", "name": "n"}}}}
	if _, _, code := f.run(sessionNew, "\n", "do it"); code != 0 || f.called("session.start")["project_id"] != "p-2" {
		t.Errorf("after Enter: exit %d, %q", code, f.calls)
	}
	// Without anybody to ask, nothing is added.
	f = &fakeDaemon{errs: map[string]error{"local.project": missing}}
	if _, _, code := f.run(sessionNew, "", "do it"); code != 1 || f.called("project.create") != nil {
		t.Errorf("without an answer: exit %d, %q", code, f.calls)
	}
}

func TestF41_listPutsFirstWhatNeedsYou(t *testing.T) {
	row := func(name, state, last string) map[string]any {
		return map[string]any{"id": name, "name": name, "project": "api", "state": state, "last_activity": last, "updated_at": 1}
	}
	f := &fakeDaemon{answers: map[string]any{"session.list": map[string]any{"sessions": []any{
		row("busy", "working", "Edit"), row("asks", "awaiting_approval", "Bash\x1b[2J\nrm"), row("idle", "awaiting_input", "Done."),
	}}}}
	out, _, code := f.run(sessionList, "")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 3 || !strings.HasPrefix(lines[0], "needs you  asks") || !strings.HasPrefix(lines[1], "your turn  idle") || !strings.HasPrefix(lines[2], "working") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if strings.ContainsAny(out, "\x1b") {
		t.Error("the text of an agent reached the terminal with a control character")
	}
	out, _, _ = f.run(sessionList, "", "--json")
	if n := strings.Count(out, "\n"); n != 3 || !json.Valid([]byte(strings.Split(out, "\n")[0])) {
		t.Errorf("--json printed %d lines: %s", n, out)
	}
	f = &fakeDaemon{answers: map[string]any{"session.list": map[string]any{"sessions": []any{}}}}
	if out, _, _ := f.run(sessionList, ""); !strings.Contains(out, brand.CLIBinary+" new") {
		t.Errorf("an empty list does not say how to start: %q", out)
	}
}

func TestF41_3_allowAndDeny(t *testing.T) {
	f := &fakeDaemon{answers: map[string]any{"local.pending": map[string]any{
		"approval_id": "a-1", "session": "fix login", "tool": "Bash", "input": map[string]string{"command": "npm test\x07"}}}}
	out, _, code := f.run(sessionAllow, "", "fix")
	if code != 0 || out != "Allowed in fix login: Bash: npm test\n" || f.called("approval.decide")["decision"] != "allow" {
		t.Errorf("allow: exit %d, %q, %q", code, out, f.calls)
	}
	f.calls = nil
	if _, _, code := f.run(sessionDeny, "", "fix login", "use", "pnpm"); code != 0 || f.called("approval.decide")["message"] != "use pnpm" {
		t.Errorf("deny: %q", f.calls)
	}
	f.calls = nil
	t.Setenv(brand.EnvPrefix+"HOOK_TOKEN", "x")
	if _, errOut, code := f.run(sessionAllow, "", "fix"); code != 1 || len(f.calls) != 0 || !strings.Contains(errOut, "cannot answer its own") {
		t.Errorf("from an agent: exit %d, %q, %q", code, errOut, f.calls)
	}
}

func TestF41_sendReadsTheStandardInput(t *testing.T) {
	f := &fakeDaemon{answers: map[string]any{"local.session": ref()}}
	if _, _, code := f.run(sessionSend, "line one\nline two\n", "fix", "-"); code != 0 || f.called("session.prompt")["text"] != "line one\nline two" {
		t.Errorf("send -: exit %d, %q", code, f.calls)
	}
	if _, _, code := f.run(sessionSend, "", "fix"); code != 2 {
		t.Errorf("without a prompt: exit %d", code)
	}
}

func TestF41_diffShowsEveryPage(t *testing.T) {
	f := &fakeDaemon{answers: map[string]any{
		"local.session": ref(), "local.prompts": map[string]any{"prompts": []any{map[string]any{"seq": 9, "text": "x"}}},
		"git.changes": map[string]any{"files": []any{map[string]any{"path": "a.go", "status": "M", "added": 1, "removed": 1}}, "added": 1, "removed": 1},
		"git.changes.diff": map[string]any{"hunks": []any{map[string]any{"header": "@@ -1 +1 @@", "lines": []any{
			map[string]string{"t": "-", "s": "old"}, map[string]string{"t": "+", "s": "new\x1b[31m"}, map[string]string{"t": " ", "s": "\tsame"}}}}},
	}}
	out, errOut, code := f.run(sessionDiff, "", "--last")
	want := "M a.go  +1 -1\n@@ -1 +1 @@\n-old\n+new�[31m\n \tsame\n\n1 files, +1 -1\n"
	if code != 0 || out != want {
		t.Errorf("exit %d, %q\n%s\nwant\n%s", code, errOut, out, want)
	}
	if f.called("git.changes")["since_seq"] != 9.0 {
		t.Errorf("--last asked %v", f.called("git.changes"))
	}
}

func TestF41_landSaysEachStepAndFailsWithTheLog(t *testing.T) {
	f := &fakeDaemon{answers: map[string]any{"local.session": ref(), "landing.enqueue": map[string]any{"landing": map[string]any{"state": "checks_failed",
		"detail": map[string]any{"log_tail": "FAIL a_test\n"}}}}}
	out, _, code := f.run(sessionLand, "", "fix")
	if code != 1 || out != "The checks failed.\n  FAIL a_test\n" {
		t.Errorf("exit %d, %q", code, out)
	}
	for _, state := range []string{"queued", "rebasing", "conflict", "resolving", "checking", "pushing"} {
		if _, ends, _ := landingWords(landingRow{State: state}); ends {
			t.Errorf("%s ends the wait", state)
		}
	}
}

func TestF41_rewindAsksAndNamesThePrompt(t *testing.T) {
	f := &fakeDaemon{answers: map[string]any{"local.session": ref(), "session.rewind": map[string]int{"files_changed": 2},
		"local.prompts": map[string]any{"prompts": []any{map[string]any{"seq": 9, "text": "last"}, map[string]any{"seq": 4, "text": "first"}}}}}
	if out, _, code := f.run(sessionRewind, "n\n", "fix"); code != 1 || f.called("session.rewind") != nil || !strings.Contains(out, "“last”") {
		t.Errorf("after no: exit %d, %q", code, out)
	}
	out, _, code := f.run(sessionRewind, "", "fix", "--prompts", "2", "--only", "files", "--yes")
	got := f.called("session.rewind")
	if code != 0 || got["seq"] != 4.0 || got["conversation"] != false || got["files"] != true || !strings.Contains(out, "2 files changed") {
		t.Errorf("exit %d, %v, %q", code, got, out)
	}
	if _, errOut, code := f.run(sessionRewind, "", "--prompts", "3", "--yes"); code != 1 || !strings.Contains(errOut, "only 2 prompts") {
		t.Errorf("too far: exit %d, %q", code, errOut)
	}
}

func TestF41_4_everyCommandSaysHowToStartTheServer(t *testing.T) {
	down := fmt.Errorf("%w: x", ctl.ErrNotRunning)
	f := &fakeDaemon{errs: map[string]error{}}
	for _, m := range []string{"local.project", "local.session", "local.pending", "session.list"} {
		f.errs[m] = down
	}
	for name, run := range map[string]func() (string, string, int){
		"new":    func() (string, string, int) { return f.run(sessionNew, "", "x") },
		"ls":     func() (string, string, int) { return f.run(sessionList, "") },
		"send":   func() (string, string, int) { return f.run(sessionSend, "", "a", "b") },
		"allow":  func() (string, string, int) { return f.run(sessionAllow, "") },
		"diff":   func() (string, string, int) { return f.run(sessionDiff, "") },
		"land":   func() (string, string, int) { return f.run(sessionLand, "") },
		"fork":   func() (string, string, int) { return f.run(sessionFork, "") },
		"rewind": func() (string, string, int) { return f.run(sessionRewind, "") },
		"end":    func() (string, string, int) { return f.run(sessionEnd, "", "a") },
	} {
		if _, errOut, code := run(); code != 1 || !strings.Contains(errOut, brand.CLIBinary+" install") {
			t.Errorf("%s: exit %d, %q", name, code, errOut)
		}
	}
}

func TestF41_namesAndWords(t *testing.T) {
	for in, want := range map[string]string{
		"fix the login test": "fix the login test",
		"Add a token-bucket rate limiter to the public API and test it": "Add a token-bucket rate limiter to the",
		"first line\nsecond": "first line",
	} {
		if got := nameOf(in); got != want {
			t.Errorf("nameOf(%q) = %q, want %q", in, got, want)
		}
	}
	if got := []string{quoted("a-b"), quoted("fix login"), quoted("it's")}; !slices.Equal(got, []string{"a-b", "'fix login'", `'it'\''s'`}) {
		t.Errorf("quoted = %q", got)
	}
}
