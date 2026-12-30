package claudecode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/agent"
)

func rewindScreens(t *testing.T) [][]string {
	t.Helper()
	b, err := os.ReadFile("testdata/rewind/menu-110x40.json")
	var rec struct{ Screens [][]string }
	if err != nil || json.Unmarshal(b, &rec) != nil {
		t.Fatal(err)
	}
	return rec.Screens
}

// rewindWalk gives the dialog the recorded screens: the one it is at, and the next one for
// each key it writes. It returns the keys, and whether the dialog came to its end.
func rewindWalk(t *testing.T, prompt string, skip int) (keys []string, done bool, err error) {
	t.Helper()
	// 0 before, 1 to 5 the list with the pointer going up, 6 the choices, 7 after.
	screens, at := rewindScreens(t), 0
	d := New(Options{}).RewindDialog(prompt, skip)
	if string(d.Open()) != "/rewind\r" {
		t.Fatalf("Open = %q", d.Open())
	}
	if _, wait, _, err := d.Next(screens[0]); err != nil || !wait {
		t.Fatalf("before the menu is drawn: wait %v, %v", wait, err)
	}
	// What the recording ends with is the prompt in the input line; then it is empty.
	cleared := slices.Clone(screens[len(screens)-1])
	for i, row := range cleared {
		if strings.HasPrefix(strings.TrimSpace(row), rewindPointer) {
			cleared[i] = rewindPointer
		}
	}
	screens = append(screens, cleared)
	for at = 1; at < len(screens); {
		w, wait, end, err := d.Next(screens[at])
		if err != nil {
			return keys, false, err
		}
		if wait {
			return keys, false, nil // at the top: the caller gives up after a while
		}
		keys = append(keys, string(w))
		if end {
			return keys, at == len(screens)-1, nil // not before the line is empty
		}
		// The key is written, and the screen still shows what it did.
		if _, wait, _, err := d.Next(screens[at]); err != nil || !wait {
			t.Fatalf("screen %d a second time: wait %v, %v", at, wait, err)
		}
		if string(w) == "\r" {
			at = 6 // the recording has the choices of the first prompt only
		} else {
			at++
		}
	}
	return keys, false, nil
}

func TestF39_1_rewindDialogFindsThePrompt(t *testing.T) {
	const up = "\x1b[A"
	for _, c := range []struct {
		name, prompt string
		skip, ups    int
	}{
		{"the last prompt", "continue", 0, 1},
		{"the same text, one earlier", "continue", 1, 3},
		{"the first prompt", "Reply only: r1", 0, 4},
		{"other quotes and spaces", "  Reply only:  r1 \n", 0, 4},
	} {
		keys, done, err := rewindWalk(t, c.prompt, c.skip)
		want := strings.Repeat(up, c.ups) + "\r" + "1" + "\x03"
		if err != nil || !done || strings.Join(keys, "") != want {
			t.Errorf("%s: %q, done %v, %v; want %q", c.name, strings.Join(keys, ""), done, err, want)
		}
	}
	// Not in the list: it goes to the top and chooses nothing.
	keys, done, err := rewindWalk(t, "Reply only: r9", 0)
	if done || err != nil || strings.ContainsAny(strings.Join(keys, ""), "\r123456789") {
		t.Errorf("an unknown prompt gave %q, done %v, %v", keys, done, err)
	}
}

// A prompt that takes several rows in the agent's input line is gone from all of them, and
// Ctrl+C is pressed once: a second one on an empty line would end the agent.
func TestF39_1_rewindClearsALongPromptOnce(t *testing.T) {
	at := func(input ...string) []string {
		return append(append([]string{"⏺ Done.", "────"}, input...), "────", "  ⏵⏵ accept edits on")
	}
	full := at("❯ Add a function that waits, and an index that", "  exports both. No commands.")
	for name, c := range map[string]struct {
		screens [][]string
		keys    string
	}{
		"it comes late and goes late": {[][]string{at("❯"), at("❯"), full, full, full, at("❯")}, "\x03"},
		"it stays":                    {slices.Repeat([][]string{full}, 40), "\x03"},
		"it never comes":              {slices.Repeat([][]string{at("❯")}, 40), ""},
	} {
		d, keys, done := &rewindDialog{step: rewindClear}, "", false
		for _, screen := range c.screens {
			w, _, end, err := d.Next(screen)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			keys += string(w)
			if done = end; done {
				break
			}
		}
		if !done || keys != c.keys {
			t.Errorf("%s: keys %q, done %v; want %q", name, keys, done, c.keys)
		}
	}
}

func TestF39_5_rewindDialogRefusesAnotherMenu(t *testing.T) {
	screens := rewindScreens(t)
	d := New(Options{}).RewindDialog("Reply only: r1", 0)
	for i := 1; i <= 5; i++ {
		if _, _, _, err := d.Next(screens[i]); err != nil {
			t.Fatal(err)
		}
	}
	changed := []string{}
	for _, row := range screens[6] {
		changed = append(changed, strings.Replace(row, "Restore conversation", "Go back", 1))
	}
	if w, _, done, err := d.Next(changed); err == nil || done || len(w) > 0 {
		t.Errorf("a menu without the choice gave %q, done %v, %v", w, done, err)
	}
	if string(d.Leave()) != "\x1b\x1b" {
		t.Errorf("Leave = %q", d.Leave())
	}
}

func TestF39_rewindRowsAreCompared(t *testing.T) {
	long := "Line one of a long prompt that goes on and on"
	for _, c := range []struct {
		row, prompt string
		want        bool
	}{
		{"Line one of a long…", long, true},
		{"Line two…", long, false},
		{"…", long, false},
		{"Line one", long, false},
		{"नमस्त", "नमस्त", true},
		{"नमस्त", "धन्यवाद", false},
	} {
		if got := rewindSame(c.row, rewindText(c.prompt)); got != c.want {
			t.Errorf("%q and %q: %v, want %v", c.row, c.prompt, got, c.want)
		}
	}
}

func TestF39_3_forkCommand(t *testing.T) {
	const from, to = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	spec := agent.SessionSpec{SessionID: to, Name: "copy", Dir: "/w", SettingsPath: "/s.json", PermissionMode: "plan", Model: "opus", Effort: "high"}
	got := strings.Join(New(Options{}).ForkCommand(from, spec).Argv, " ")
	want := "claude --resume " + from + " --fork-session --session-id " + to + " --name copy --settings /s.json --permission-mode plan --model opus --effort high"
	if got != want {
		t.Errorf("ForkCommand = %q, want %q", got, want)
	}
	for name, change := range map[string]func(*agent.SessionSpec, *string){
		"no source":           func(_ *agent.SessionSpec, f *string) { *f = "x" },
		"itself":              func(_ *agent.SessionSpec, f *string) { *f = to },
		"unknown effort":      func(s *agent.SessionSpec, _ *string) { s.Effort = "extreme" },
		"a mode without asks": func(s *agent.SessionSpec, _ *string) { s.PermissionMode = "bypassPermissions" },
		"a name with a break": func(s *agent.SessionSpec, _ *string) { s.Name = "a\nb" },
	} {
		s, f := spec, from
		change(&s, &f)
		if c := New(Options{}).ForkCommand(f, s); c.Argv != nil {
			t.Errorf("%s: %v, want no command", name, c.Argv)
		}
	}
}

func TestF15_planDecisionCarriesTheMode(t *testing.T) {
	a := New(Options{})
	req := agent.ApprovalRequest{Tool: planTool, Input: json.RawMessage(`{"plan":"# Do it"}`)}
	b, err := a.EncodeDecision(agent.Decision{Behavior: behaviorAllow, PermissionMode: "acceptEdits"}, req)
	if err != nil || !strings.Contains(string(b), `"updatedPermissions":[{"destination":"session","mode":"acceptEdits","type":"setMode"}]`) ||
		!strings.Contains(string(b), `"updatedInput":{"plan":"# Do it"}`) {
		t.Errorf("EncodeDecision = %s, %v", b, err)
	}
	if _, err := a.EncodeDecision(agent.Decision{Behavior: behaviorAllow, PermissionMode: "bypassPermissions"}, req); err == nil {
		t.Error("a plan was allowed to go on without asking")
	}
}

func TestF14_eventsCarryTheModeInForce(t *testing.T) {
	a := New(Options{})
	for mode, want := range map[string]string{"plan": "plan", "acceptEdits": "acceptEdits", "auto": "auto", "bypassPermissions": "bypassPermissions", "manual": "default", "unheard of": ""} {
		evs, _, err := a.Normalize(agent.HookEvent{Name: "Stop", Raw: json.RawMessage(`{"permission_mode":"` + mode + `","last_assistant_message":"ok"}`)})
		if err != nil || len(evs) == 0 || evs[0].PermissionMode != want {
			t.Errorf("mode %s: %+v, %v; want %q", mode, evs, err, want)
		}
	}
}

func TestF14_commandsAreListed(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	write := func(root, name, text string) {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(home, "commands/same.md", "---\ndescription: \"Mine\"\n---\nx")
	write(home, "skills/tidy/SKILL.md", "---\nname: tidy\ndescription: >\n  Tidies\n  the code\nother: x\n---\n")
	write(project, ".claude/commands/same.md", "---\ndescription: The project's\n---\n")
	write(project, ".claude/commands/deploy.md", "# Deploy to staging\n\nRun it.")
	var got []string
	for _, c := range New(Options{}).Commands(project, agent.Env{ConfigDirVar + "=" + home}) {
		got = append(got, c.Name+"|"+c.Description+"|"+string(c.Source))
	}
	want := "deploy|Deploy to staging|project same|Mine|member tidy|Tidies the code|member compact|Shorten the conversation, so that the agent can go on longer|agent"
	if strings.Join(got, " ") != want {
		t.Errorf("Commands =\n%s\nwant\n%s", strings.Join(got, " "), want)
	}
}
