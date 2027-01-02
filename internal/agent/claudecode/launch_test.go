package claudecode

import (
	"bytes"
	"encoding/json"
	"maps"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/brand"
)

const launchSessionID = "0f8fad5b-d9cb-469f-a165-70867728950e"

// launchToken stands in for a hook token.
const launchToken = "fake-hook-token-for-launch-tests"

// launchPath makes a slash path absolute on the system the test runs on.
func launchPath(p string) string {
	if runtime.GOOS == "windows" {
		return `C:` + filepath.FromSlash(p)
	}
	return p
}

func launchSpec() agent.SessionSpec {
	return agent.SessionSpec{
		SessionID:    launchSessionID,
		Name:         "fix the login page",
		Dir:          launchPath("/work/my project"),
		SettingsPath: launchPath("/data dir/sessions/one/settings.json"),
		Executable:   launchPath("/opt/my tools/daemon"),
		Env:          agent.Env{"A=1", brand.EnvPrefix + "HOOK_TOKEN=" + launchToken},
	}
}

func TestF12_B_sessionCommandsGolden(t *testing.T) {
	a := New(Options{})
	plain := launchSpec()
	full := launchSpec()
	full.PermissionMode, full.Model = "acceptEdits", "opus"
	modeOnly := launchSpec()
	modeOnly.PermissionMode = "plan"
	modelOnly := launchSpec()
	modelOnly.Model = "sonnet"
	defaultMode := launchSpec()
	defaultMode.PermissionMode = "default"
	settings := plain.SettingsPath

	for name, c := range map[string]struct {
		got  agent.Command
		want []string
	}{
		"launch": {a.LaunchCommand(plain), []string{
			"claude", "--session-id", launchSessionID, "--name", "fix the login page", "--settings", settings,
		}},
		"launch with both flags": {a.LaunchCommand(full), []string{
			"claude", "--session-id", launchSessionID, "--name", "fix the login page", "--settings", settings,
			"--permission-mode", "acceptEdits", "--model", "opus",
		}},
		"launch with a mode": {a.LaunchCommand(modeOnly), []string{
			"claude", "--session-id", launchSessionID, "--name", "fix the login page", "--settings", settings,
			"--permission-mode", "plan",
		}},
		"launch with a model": {a.LaunchCommand(modelOnly), []string{
			"claude", "--session-id", launchSessionID, "--name", "fix the login page", "--settings", settings,
			"--model", "sonnet",
		}},
		"launch with the default mode": {a.LaunchCommand(defaultMode), []string{
			"claude", "--session-id", launchSessionID, "--name", "fix the login page", "--settings", settings,
			"--permission-mode", "default",
		}},
		"resume": {a.ResumeCommand(plain), []string{
			"claude", "--resume", launchSessionID, "--settings", settings,
		}},
		"resume with both flags": {a.ResumeCommand(full), []string{
			"claude", "--resume", launchSessionID, "--settings", settings,
			"--permission-mode", "acceptEdits", "--model", "opus",
		}},
	} {
		if !slices.Equal(c.got.Argv, c.want) {
			t.Errorf("%s: argv = %q, want %q", name, c.got.Argv, c.want)
		}
		if c.got.Dir != plain.Dir {
			t.Errorf("%s: dir = %q, want %q", name, c.got.Dir, plain.Dir)
		}
		if !slices.Equal(c.got.Env, plain.Env) {
			t.Errorf("%s: the environment is not the one of the spec", name)
		}
	}
}

func TestF12_B_badInputGivesNoCommand(t *testing.T) {
	a := New(Options{})
	for name, c := range map[string]struct {
		change     func(*agent.SessionSpec)
		launchOnly bool
	}{
		"empty session id":       {change: func(s *agent.SessionSpec) { s.SessionID = "" }},
		"session id not a UUID":  {change: func(s *agent.SessionSpec) { s.SessionID = "--dangerously-skip-permissions" }},
		"UUID with a tail":       {change: func(s *agent.SessionSpec) { s.SessionID = launchSessionID + "\n" }},
		"newline in the name":    {change: func(s *agent.SessionSpec) { s.Name = "a\nb" }, launchOnly: true},
		"escape in the name":     {change: func(s *agent.SessionSpec) { s.Name = "a\x1bb" }, launchOnly: true},
		"delete in the name":     {change: func(s *agent.SessionSpec) { s.Name = "a\x7fb" }, launchOnly: true},
		"C1 control in the name": {change: func(s *agent.SessionSpec) { s.Name = "a\u009bb" }, launchOnly: true},
		"bypassPermissions":      {change: func(s *agent.SessionSpec) { s.PermissionMode = "bypassPermissions" }},
		"dontAsk":                {change: func(s *agent.SessionSpec) { s.PermissionMode = "dontAsk" }},
		"unknown mode":           {change: func(s *agent.SessionSpec) { s.PermissionMode = "careful" }},
		"relative dir":           {change: func(s *agent.SessionSpec) { s.Dir = "work" }},
		"empty dir":              {change: func(s *agent.SessionSpec) { s.Dir = "" }},
		"relative settings path": {change: func(s *agent.SessionSpec) { s.SettingsPath = "settings.json" }},
		"empty settings path":    {change: func(s *agent.SessionSpec) { s.SettingsPath = "" }},
	} {
		spec := launchSpec()
		c.change(&spec)
		if got := a.LaunchCommand(spec); got.Argv != nil {
			t.Errorf("%s: launch argv = %q, want none", name, got.Argv)
		}
		if got := a.ResumeCommand(spec); !c.launchOnly && got.Argv != nil {
			t.Errorf("%s: resume argv = %q, want none", name, got.Argv)
		}
	}
}

// launchSettings decodes a settings file into its hooks by event, checking that every
// event has exactly one group with one hook and that there is nothing beside them.
func launchSettings(t *testing.T, data []byte) map[string]map[string]any {
	t.Helper()
	if !json.Valid(data) {
		t.Fatal("the settings file is not valid JSON")
	}
	var doc map[string]map[string][]map[string][]map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("the settings file has another shape: %v", err)
	}
	if len(doc) != 1 {
		t.Fatalf("the settings file has %d top keys, want only hooks", len(doc))
	}
	out := map[string]map[string]any{}
	for event, groups := range doc["hooks"] {
		if len(groups) != 1 || len(groups[0]) != 1 || len(groups[0]["hooks"]) != 1 {
			t.Fatalf("%s: want one group without a matcher holding one hook", event)
		}
		out[event] = groups[0]["hooks"][0]
	}
	return out
}

// launchEvents are the events of SPEC 3.8, written out again so that the test does not
// take them from the code it checks.
func launchEvents() []string {
	return []string{
		"SessionStart", "SessionEnd", "UserPromptSubmit", "MessageDisplay", "PreToolUse",
		"PostToolUse", "PostToolUseFailure", "PermissionRequest", "Notification", "Stop",
		"StopFailure", "SubagentStart", "SubagentStop", "PreCompact", "PostCompact", "CwdChanged",
	}
}

func launchCheckHooks(t *testing.T, hooks map[string]map[string]any, events []string, executable string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(hooks))
	want := slices.Sorted(slices.Values(events))
	if !slices.Equal(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
	for event, hook := range hooks {
		expect := map[string]any{
			"type":      "command",
			"command":   executable,
			"args":      []any{"hook", "claude", launchSessionID},
			"timeout":   float64(5),
			"onFailure": "continue",
		}
		if event == "PermissionRequest" {
			expect["timeout"] = float64(86400)
			expect["statusMessage"] = brand.ApprovalStatus
		}
		if !reflect.DeepEqual(hook, expect) {
			t.Errorf("%s: hook = %v, want %v", event, hook, expect)
		}
	}
}

func TestF12_B_settingsFile(t *testing.T) {
	spec := launchSpec()
	files := New(Options{}).HookConfig(spec)
	if len(files) != 1 {
		t.Fatalf("HookConfig lists %d files, want 1", len(files))
	}
	f := files[0]
	if f.Path != spec.SettingsPath {
		t.Errorf("path = %q, want %q", f.Path, spec.SettingsPath)
	}
	if f.Mode != 0o600 {
		t.Errorf("mode = %o, want 600", f.Mode)
	}
	if bytes.Contains(f.Data, []byte(launchToken)) {
		t.Error("the settings file holds the hook token")
	}
	hooks := launchSettings(t, f.Data)
	if len(hooks) != 16 {
		t.Errorf("%d events, want 16", len(hooks))
	}
	launchCheckHooks(t, hooks, launchEvents(), spec.Executable)
}

func TestF12_B_interruptHookFollowsTheVersion(t *testing.T) {
	a := New(Options{})
	for version, registered := range map[string]bool{
		"":                         false,
		"unknown":                  false,
		"2.1":                      false,
		"2.1.295":                  false,
		"2.1.334":                  false,
		"99999999999999999999.0.0": false,
		"2.1.335":                  true,
		"2.1.357":                  true,
		"2.2.0":                    true,
		"3.0.0":                    true,
	} {
		spec := launchSpec()
		spec.AgentVersion = version
		files := a.HookConfig(spec)
		if len(files) != 1 {
			t.Fatalf("version %q: HookConfig lists %d files, want 1", version, len(files))
		}
		events := launchEvents()
		if registered {
			events = append(events, "Interrupt")
		}
		launchCheckHooks(t, launchSettings(t, files[0].Data), events, spec.Executable)
	}
}

func TestF12_B_pathsSurviveUnchanged(t *testing.T) {
	for name, path := range map[string]string{
		"spaces":  "/Applications/My Tools/bin/daemon",
		"windows": `C:\Program Files\My Tools & "more"\daemon.exe`,
		"UNC":     `\\server\share name\daemon.exe`,
	} {
		data, err := hookSettings(path, launchSessionID, "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		launchCheckHooks(t, launchSettings(t, data), launchEvents(), path)
	}

	spec := launchSpec()
	spec.SettingsPath = launchPath("/a folder/with  two spaces/settings.json")
	argv := New(Options{}).LaunchCommand(spec).Argv
	if !slices.Contains(argv, spec.SettingsPath) {
		t.Errorf("argv = %q, want the settings path %q as one argument", argv, spec.SettingsPath)
	}
}

func TestF12_B_badInputGivesNoSettingsFile(t *testing.T) {
	a := New(Options{})
	for name, change := range map[string]func(*agent.SessionSpec){
		"session id not a UUID":  func(s *agent.SessionSpec) { s.SessionID = "one" },
		"relative settings path": func(s *agent.SessionSpec) { s.SettingsPath = "settings.json" },
		"relative executable":    func(s *agent.SessionSpec) { s.Executable = "daemon" },
		"empty executable":       func(s *agent.SessionSpec) { s.Executable = "" },
	} {
		spec := launchSpec()
		change(&spec)
		if files := a.HookConfig(spec); len(files) != 0 {
			t.Errorf("%s: HookConfig lists %d files, want none", name, len(files))
		}
	}
}
