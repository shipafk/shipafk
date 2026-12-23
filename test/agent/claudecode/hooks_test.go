//go:build agent

package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	hkIdleTimeout    = 90 * time.Second // the agent reports an idle prompt after about a minute
	hkExamplesFolder = "q09-events"
	hkFixedSession   = "00000000-0000-4000-8000-000000000000"
	hkFixedUser      = "user"
	hkFixedSummary   = "<summary>\nThe session was compacted.\n</summary>"
)

// hkRequired are the events that the steps of the ordinary session bring about. The other
// events are recorded when they happen to arrive.
var hkRequired = []string{
	"SessionStart", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "PostToolUse",
	"PostToolUseFailure", "Stop", "SubagentStart", "SubagentStop", "PreCompact",
	"PostCompact", "CwdChanged", "SessionEnd",
}

// hkRecord is what one ordinary session left behind. It outlives the session's rig.
type hkRecord struct {
	calls      []hookCall
	sessionID  string
	repo       string
	unfinished []string // the steps that did not end as expected
}

// hkOrdinary is the ordinary session of this run, so that the checks that need one share it
// and use the person's plan once. The tests of this package do not run in parallel.
var hkOrdinary *hkRecord

// hkCommand types a slash command and presses Enter.
func hkCommand(r *rig, command string) {
	r.t.Helper()
	r.keys([]byte(command))
	time.Sleep(pasteGap)
	r.keys([]byte("\r"))
}

// hkTurn sends a prompt and reports whether a turn ended after it.
func hkTurn(r *rig, text string) bool {
	r.t.Helper()
	before := len(r.hooks("Stop"))
	r.prompt(text)
	ended := permTurn(r, before+1, permTurnTimeout)
	r.waitQuiet(time.Second, 10*time.Second)
	return ended
}

// hkDrive runs the ordinary session, or returns the one this run already has.
func hkDrive(t *testing.T) *hkRecord {
	t.Helper()
	if hkOrdinary != nil {
		return hkOrdinary
	}
	r := newRig(t, map[string]hookReply{"PermissionRequest": {output: permAllow()}})
	if err := os.Mkdir(filepath.Join(r.dir, "sub"), 0o700); err != nil {
		t.Fatalf("make the folder to change into: %v", err)
	}
	rec := &hkRecord{sessionID: r.sessionID, repo: r.dir}
	step := func(name string, done bool) {
		if !done {
			rec.unfinished = append(rec.unfinished, name)
		}
	}
	arrives := func(name string, timeout time.Duration) bool {
		return permAwait(r, timeout, func() bool { return len(r.hooks(name)) > 0 })
	}

	step("prompt", hkTurn(r, "Reply with only the word ready."))
	step("edit", hkTurn(r, "Read README.md, then use your Edit tool to change the word scratch to sample in it."))
	step("failing command", hkTurn(r, "Use your shell tool to run exactly this command once, "+
		"and do not retry or repair it: git rev-parse --verify no-such-ref"))

	ended := hkTurn(r, "Use the Agent tool to start one general-purpose subagent, in the foreground, "+
		"whose whole task is to reply with the word done. Wait for it.")
	stopped := arrives("SubagentStop", permTurnTimeout)
	r.waitQuiet(3*time.Second, time.Minute)
	step("subagent", ended && stopped)

	hkCommand(r, "/compact")
	step("manual compact", arrives("PostCompact", permTurnTimeout))
	r.waitQuiet(3*time.Second, time.Minute)

	step("change of folder", hkTurn(r, "Use your shell tool to run exactly this command and nothing else: cd sub"))

	// Not one of the steps: a prompt left alone brings a Notification.
	arrives("Notification", hkIdleTimeout)

	hkCommand(r, "/exit")
	step("exit", permAwait(r, 2*closeTimeout, r.hasExited))

	for _, name := range hookEvents {
		rec.calls = append(rec.calls, r.hooks(name)...)
	}
	hkOrdinary = rec
	return rec
}

// hkSplit returns the events that are in calls and those that are not, in the rig's order.
func hkSplit(calls []hookCall) (arrived, missing []string) {
	for _, name := range hookEvents {
		if slices.ContainsFunc(calls, func(c hookCall) bool { return c.Name == name }) {
			arrived = append(arrived, name)
		} else {
			missing = append(missing, name)
		}
	}
	return arrived, missing
}

func TestQ09_e_everyEvent(t *testing.T) {
	result := permResult(t)
	rec := hkDrive(t)

	arrived, missing := hkSplit(rec.calls)
	for _, name := range missing {
		if slices.Contains(hkRequired, name) {
			t.Errorf("no %s hook arrived", name)
		}
	}
	if len(rec.unfinished) > 0 {
		t.Errorf("steps that did not finish: %s", strings.Join(rec.unfinished, ", "))
	}
	*result = fmt.Sprintf("arrived %d of %d: %v; missing: %v; unfinished steps: %v",
		len(arrived), len(hookEvents), arrived, missing, rec.unfinished)
}

// hkRule replaces one personal or changing text by a fixed one.
type hkRule struct {
	old, with string
	fold      bool // match in any letter case
	personal  bool // an example that still holds old must not be written
}

func (rule hkRule) pattern() *regexp.Regexp {
	p := regexp.QuoteMeta(rule.old)
	if rule.fold {
		p = "(?i)" + p
	}
	return regexp.MustCompile(p)
}

func hkWordRune(c rune) bool { return unicode.IsLetter(c) || unicode.IsDigit(c) }

// apply replaces the occurrences of old that are not part of a longer word.
func (rule hkRule) apply(s string) string {
	first, _ := utf8.DecodeRuneInString(rule.old)
	last, _ := utf8.DecodeLastRuneInString(rule.old)
	var b strings.Builder
	done := 0
	for _, m := range rule.pattern().FindAllStringIndex(s, -1) {
		before, _ := utf8.DecodeLastRuneInString(s[:m[0]])
		after, _ := utf8.DecodeRuneInString(s[m[1]:])
		if (hkWordRune(first) && hkWordRune(before)) || (hkWordRune(last) && hkWordRune(after)) {
			continue
		}
		b.WriteString(s[done:m[0]])
		b.WriteString(rule.with)
		done = m[1]
	}
	b.WriteString(s[done:])
	return b.String()
}

var hkNotInFolderName = regexp.MustCompile(`[^A-Za-z0-9]`)

// hkFolderName is path as it appears in the name of a transcript's folder.
func hkFolderName(path string) string { return hkNotInFolderName.ReplaceAllString(path, "-") }

// hkRules lists the replacements for a session, longest paths first so that a path inside
// the home folder is replaced before the home folder is.
func hkRules(sessionID, repo string) ([]hkRule, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errors.New("the home folder is unknown")
	}
	current, err := user.Current()
	if err != nil {
		return nil, errors.New("the user name is unknown")
	}
	windows := runtime.GOOS == "windows"
	fixedRepo, fixedHome := "/work/repo", "/home/"+hkFixedUser
	if windows {
		fixedRepo, fixedHome = `C:\work\repo`, `C:\Users\`+hkFixedUser
	}

	rules := []hkRule{{old: sessionID, with: hkFixedSession, fold: true, personal: true}}
	addPath := func(path, with string, personal bool) {
		rules = append(rules, hkRule{old: path, with: with, fold: windows, personal: personal})
		if slashed := filepath.ToSlash(path); slashed != path {
			rules = append(rules, hkRule{old: slashed, with: filepath.ToSlash(with), fold: windows, personal: personal})
		}
	}
	addPath(repo, fixedRepo, false)
	// The agent names the folder that holds a transcript after the repository's path, with
	// every other character than a letter or digit turned into a dash.
	repos := []string{repo}
	if resolved, err := filepath.EvalSymlinks(repo); err == nil && resolved != repo {
		repos = append(repos, resolved)
	}
	slices.SortFunc(repos, func(a, b string) int { return len(b) - len(a) })
	for _, r := range repos {
		rules = append(rules, hkRule{old: hkFolderName(r), with: hkFolderName(fixedRepo), fold: windows})
	}
	homes := []string{home}
	if resolved, err := filepath.EvalSymlinks(home); err == nil && resolved != home {
		homes = append(homes, resolved)
	}
	slices.SortFunc(homes, func(a, b string) int { return len(b) - len(a) })
	for _, h := range homes {
		if len(filepath.Clean(h)) > 1 { // never the root folder
			addPath(filepath.Clean(h), fixedHome, true)
		}
	}
	// On Windows the name may come as DOMAIN\name; the profile folder may differ from it.
	name := current.Username[strings.LastIndex(current.Username, `\`)+1:]
	for _, n := range []string{name, filepath.Base(home)} {
		if len(n) > 1 {
			rules = append(rules, hkRule{old: n, with: hkFixedUser, fold: true, personal: true})
		}
	}
	return rules, nil
}

func hkScrubString(s string, rules []hkRule) string {
	for _, rule := range rules {
		s = rule.apply(s)
	}
	return s
}

// hkScrubValue rewrites the strings of a decoded JSON value and nothing else. It refuses
// when an object key would change, because that would change the structure of the event.
func hkScrubValue(v any, rules []hkRule) (any, error) {
	switch v := v.(type) {
	case string:
		return hkScrubString(v, rules), nil
	case []any:
		for i := range v {
			scrubbed, err := hkScrubValue(v[i], rules)
			if err != nil {
				return nil, err
			}
			v[i] = scrubbed
		}
	case map[string]any:
		for key := range v {
			if hkScrubString(key, rules) != key {
				return nil, errors.New("an object key holds personal text, so replacing it would change the structure")
			}
			// A compaction summary repeats the person's own instructions: none of it is kept.
			if _, ok := v[key].(string); ok && key == "compact_summary" {
				v[key] = hkFixedSummary
				continue
			}
			scrubbed, err := hkScrubValue(v[key], rules)
			if err != nil {
				return nil, err
			}
			v[key] = scrubbed
		}
	}
	return v, nil
}

// hkScrub returns the event with the replacements made, indented. Its errors hold no part
// of the event.
func hkScrub(event json.RawMessage, rules []hkRule) ([]byte, error) {
	d := json.NewDecoder(bytes.NewReader(event))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, errors.New("the event is not JSON")
	}
	v, err := hkScrubValue(v, rules)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	if err := e.Encode(v); err != nil {
		return nil, errors.New("the event cannot be encoded")
	}
	// Personal text inside a longer word is not replaced; such an example is not written.
	lower := strings.ToLower(out.String())
	for _, rule := range rules {
		old := strings.ToLower(rule.old)
		if rule.personal && !strings.Contains(strings.ToLower(rule.with), old) && strings.Contains(lower, old) {
			return nil, errors.New("personal text is left inside a longer word")
		}
	}
	return out.Bytes(), nil
}

// hkSave writes the first event of each name in calls to dir and returns the names written.
func hkSave(t *testing.T, dir string, calls []hookCall, rules []hkRule) []string {
	t.Helper()
	var written []string
	for _, name := range hookEvents {
		i := slices.IndexFunc(calls, func(c hookCall) bool { return c.Name == name })
		if i < 0 {
			continue
		}
		data, err := hkScrub(calls[i].Event, rules)
		if err != nil {
			t.Errorf("%s is not saved: %v", name, err)
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name+".json"), data, 0o600); err != nil {
			t.Errorf("save %s: %v", name, err)
			continue
		}
		written = append(written, name)
	}
	return written
}

func TestQ09_e_saveExamples(t *testing.T) {
	result := permResult(t)
	rec := hkDrive(t)

	dir := filepath.Join(os.TempDir(), hkExamplesFolder)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("make the examples folder: %v", err)
	}
	for _, name := range hookEvents { // no example of an earlier run stays behind
		if err := os.Remove(filepath.Join(dir, name+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("remove the earlier example of %s: %v", name, err)
		}
	}
	rules, err := hkRules(rec.sessionID, rec.repo)
	if err != nil {
		t.Fatal(err)
	}
	written := hkSave(t, dir, rec.calls, rules)

	// The ordinary session has no failed turn. A model that does not exist makes one.
	t.Run("stopFailure", func(t *testing.T) {
		r := newRig(t, nil, withEnv("ANTHROPIC_MODEL=no-such-model"))
		r.prompt("Reply with only the word ready.")
		if !permAwait(r, permTurnTimeout, func() bool { return len(r.hooks("StopFailure")) > 0 }) {
			t.Errorf("no StopFailure hook arrived; arrived: %s", r.arrived())
			return
		}
		rules, err := hkRules(r.sessionID, r.dir)
		if err != nil {
			t.Fatal(err)
		}
		written = append(written, hkSave(t, dir, r.hooks("StopFailure"), rules)...)
	})

	var missing []string
	for _, name := range hookEvents {
		if !slices.Contains(written, name) {
			missing = append(missing, name)
		}
	}
	t.Logf("examples are in %s; read them before you copy them into the repository", dir)
	*result = fmt.Sprintf("folder=%s, saved %d of %d, not saved: %v", dir, len(written), len(hookEvents), missing)
}

// hkGoesOn asks for a turn that needs a tool and reports whether the turn ended and whether
// the agent's answer shows that the tool ran.
func hkGoesOn(r *rig) (ended, read bool) {
	r.t.Helper()
	// The second word of the README the rig writes.
	ended = hkTurn(r, "Read README.md with your Read tool, then reply with only the second word in it.")
	read = strings.Contains(strings.ToLower(permLastMessage(r)), "scratch")
	return ended, read
}

func TestQ09_e_failurePolicy(t *testing.T) {
	result := permResult(t)
	exits, missing := "not reached", "not reached"
	defer func() { *result = "hook exits 1: " + exits + "; hook program does not exist: " + missing }()

	t.Run("exitsOne", func(t *testing.T) {
		hooks := map[string]hookReply{}
		for _, name := range hookEvents {
			hooks[name] = hookReply{exit: 1}
		}
		r := newRig(t, hooks)
		ended, read := hkGoesOn(r)
		ran := len(r.hooks("PreToolUse")) > 0
		if !ended || !read || !ran {
			t.Errorf("turn ended=%t, tool result in the answer=%t, PreToolUse ran=%t; want all true", ended, read, ran)
		}
		exits = fmt.Sprintf("turn ended=%t, tool result in the answer=%t, PreToolUse ran=%t", ended, read, ran)
	})

	t.Run("doesNotExist", func(t *testing.T) {
		absent := filepath.Join(tempDir(t), "no-such-program")
		hooks := map[string]hookReply{}
		for _, name := range hookEvents {
			// These two stay, or nothing tells that the agent is up and that the turn ended.
			if name != "SessionStart" && name != "Stop" {
				hooks[name] = hookReply{program: absent}
			}
		}
		r := newRig(t, hooks)
		ended, read := hkGoesOn(r)
		if !ended || !read {
			t.Errorf("turn ended=%t, tool result in the answer=%t; want both true", ended, read)
		}
		missing = fmt.Sprintf("turn ended=%t, tool result in the answer=%t", ended, read)
	})
}

// hkEvent holds the fields that the resume check reads.
type hkEvent struct {
	SessionID string `json:"session_id"`
	Source    string `json:"source"`
}

func hkParse(t *testing.T, c hookCall) hkEvent {
	t.Helper()
	var e hkEvent
	if err := json.Unmarshal(c.Event, &e); err != nil {
		t.Errorf("the %s event cannot be read", c.Name)
	}
	return e
}

func TestQ09_e_resume(t *testing.T) {
	result := permResult(t)
	r := newRig(t, nil)

	first := hkParse(t, r.waitHook("SessionStart", startTimeout))
	if !hkTurn(r, "Reply with only the word ready.") {
		t.Fatal("the first turn did not end")
	}
	r.quit(2 * closeTimeout)
	prompts, stops := len(r.hooks("UserPromptSubmit")), len(r.hooks("Stop"))

	r.resume()
	resumed := hkParse(t, r.waitHook("SessionStart", startTimeout))
	ended := hkTurn(r, "Reply with only the word again.")

	after := append(r.hooks("UserPromptSubmit")[prompts:], r.hooks("Stop")[stops:]...)
	fired := len(r.hooks("UserPromptSubmit")) > prompts && len(r.hooks("Stop")) > stops
	same := first.SessionID == r.sessionID && resumed.SessionID == r.sessionID
	for _, c := range after {
		same = same && hkParse(t, c).SessionID == r.sessionID
	}
	if !same {
		t.Error("the session id is not the same before and after the resume")
	}
	if !ended || !fired {
		t.Errorf("after the resume: turn ended=%t, prompt and stop hooks fired=%t", ended, fired)
	}
	*result = fmt.Sprintf("same session id=%t, hooks fire after resume=%t, turn ended=%t, SessionStart source=%q",
		same, fired, ended, resumed.Source)
}

// hkKeys lists the keys of a JSON object, those of nested objects as "outer.inner".
func hkKeys(prefix string, object map[string]any) []string {
	var keys []string
	for _, k := range slices.Sorted(maps.Keys(object)) {
		keys = append(keys, prefix+k)
		if inner, ok := object[k].(map[string]any); ok {
			keys = append(keys, hkKeys(prefix+k+".", inner)...)
		}
	}
	return keys
}

func TestQ09_e_authStatusKeys(t *testing.T) {
	result := permResult(t)
	claude := requireClaude(t)

	ctx, cancel := context.WithTimeout(t.Context(), cliTimeout)
	defer cancel()
	// The output names the account: nothing but its keys leaves this function.
	out, err := claudeAuthStatus(ctx, claude)
	if err != nil {
		t.Fatal("`claude auth status` failed: run `claude auth login` and run the tests again")
	}
	var status map[string]any
	if err := json.Unmarshal(out, &status); err != nil {
		t.Fatal("`claude auth status` did not print a JSON object")
	}
	keys := hkKeys("", status)
	if len(keys) == 0 {
		t.Error("`claude auth status` printed an object without keys")
	}
	*result = fmt.Sprintf("keys of claude auth status: %s", strings.Join(keys, ", "))
}
