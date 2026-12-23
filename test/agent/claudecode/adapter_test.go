//go:build agent

package claudecode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	adapter "github.com/shipafk/shipafk/internal/agent/claudecode"
	"github.com/shipafk/shipafk/internal/testkit"
)

// The real adapter against the real agent: detect, launch, normalise, allow, deny, resume.
// The settings file is the adapter's own, with only the command of each hook replaced by
// the rig's recorder; the exec form of the real command is checked by the hook command's
// tests.

const adapterDenied = "denied.txt"

// adapterSettings writes the adapter's settings file for spec, with every hook pointed at
// the recorder, and returns the events it registers.
func adapterSettings(t *testing.T, r *rig, a *adapter.Adapter, spec agent.SessionSpec, program string) []string {
	t.Helper()
	files := a.HookConfig(spec)
	if len(files) != 1 || files[0].Path != spec.SettingsPath {
		t.Fatalf("HookConfig lists %d files, want the settings file", len(files))
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []map[string]any `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(files[0].Data, &doc); err != nil {
		t.Fatalf("the settings file is not JSON: %v", err)
	}
	var events []string
	specs := map[string]recorderSpec{}
	for name, groups := range doc.Hooks {
		events = append(events, name)
		for _, g := range groups {
			for _, h := range g.Hooks {
				h["command"], h["args"] = program, []string{r.records, name}
			}
		}
		specs[name] = recorderSpec{Ask: name == "PermissionRequest"}
	}
	r.writeJSON(spec.SettingsPath, doc)
	r.writeJSON(filepath.Join(r.records, repliesFile), specs)
	return events
}

// adapterArgs checks the adapter's command and returns its arguments without the program
// and without the settings flag, which the rig adds with the same path.
func adapterArgs(t *testing.T, cmd agent.Command, spec agent.SessionSpec) []string {
	t.Helper()
	i := slices.Index(cmd.Argv, "--settings")
	if i < 1 || i+1 >= len(cmd.Argv) || cmd.Argv[i+1] != spec.SettingsPath || cmd.Dir != spec.Dir {
		t.Fatalf("the command names no settings file or another folder: %d arguments", len(cmd.Argv))
	}
	return slices.Delete(slices.Clone(cmd.Argv[1:]), i-1, i+1)
}

// adapterEvents normalises every recorded hook call and returns the kinds seen.
func adapterEvents(t *testing.T, r *rig, a *adapter.Adapter) map[string]bool {
	t.Helper()
	calls, err := readCalls(r.records)
	if err != nil {
		t.Fatalf("read the hook records: %v", err)
	}
	kinds := map[string]bool{}
	for _, c := range calls {
		events, approval, err := a.Normalize(agent.HookEvent{Name: c.Name, Raw: c.Event})
		if err != nil {
			t.Errorf("Normalize %s: %v", c.Name, err)
			continue
		}
		if c.Name == "PermissionRequest" && (approval == nil || approval.Tool == "" || len(approval.Input) == 0) {
			t.Error("Normalize gave no approval request for a PermissionRequest")
		}
		for _, e := range events {
			kinds[e.Kind] = true
		}
	}
	return kinds
}

func TestF12_adapterDetectLaunchNormalizeAllowDenyResume(t *testing.T) {
	claude := requireClaude(t)
	a := adapter.New(adapter.Options{})

	inst, err := a.Detect(t.Context())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !newEnough(inst.Version) || !filepath.IsAbs(inst.Path) {
		t.Fatalf("Detect found version %q", inst.Version)
	}
	// Only whether it is signed in is checked: the rest names the account.
	if st, err := a.AuthStatus(t.Context(), nil); err != nil || !st.SignedIn {
		t.Fatalf("AuthStatus: signed in %t, %v", st.SignedIn, err)
	}

	r := &rig{
		t: t, claude: claude, dir: tempDir(t), records: tempDir(t), sessionID: newUUID(t),
		cols: 120, rows: 40, hooked: true, returned: map[string]int{},
	}
	r.settings = filepath.Join(r.records, "settings.json")
	initRepo(t, r.dir)
	helper := testkit.HelperCommand(t, hookHelper)
	r.env = slices.Clone(helper.Env[len(helper.Env)-2:])

	spec := agent.SessionSpec{
		SessionID: r.sessionID, Name: "adapter check", Dir: r.dir, SettingsPath: r.settings,
		Executable: helper.Path, PermissionMode: "default", AgentVersion: inst.Version,
	}
	events := adapterSettings(t, r, a, spec, helper.Path)
	for _, name := range hookEvents {
		if !slices.Contains(events, name) {
			t.Errorf("the adapter registers no %s hook", name)
		}
	}

	// The answer to the next permission requests: allow, then deny.
	var behavior atomic.Value
	behavior.Store("allow")
	t.Cleanup(r.close)
	r.startAnswers(map[string]hookReply{"PermissionRequest": {answer: func(raw json.RawMessage) string {
		_, req, err := a.Normalize(agent.HookEvent{Name: "PermissionRequest", Raw: raw})
		if err != nil || req == nil {
			t.Errorf("Normalize the permission request: %v", err)
			return "{}"
		}
		reply, err := a.EncodeDecision(agent.Decision{Behavior: behavior.Load().(string)}, *req)
		if err != nil {
			t.Errorf("EncodeDecision: %v", err)
			return "{}"
		}
		return string(reply)
	}}})

	// Launch.
	r.start(adapterArgs(t, a.LaunchCommand(spec), spec)...)

	// Allow.
	r.keys(a.PromptBytes(permPrompt))
	r.waitHook("PermissionRequest", permTurnTimeout)
	if !permTurn(r, 1, permTurnTimeout) || !permExists(r, permProbe) {
		t.Fatalf("after allow the turn did not end with %s in place", permProbe)
	}

	// Deny.
	behavior.Store("deny")
	r.waitQuiet(time.Second, 10*time.Second)
	r.keys(a.PromptBytes(strings.ReplaceAll(permPrompt, permProbe, adapterDenied)))
	r.waitHook("PermissionRequest", permTurnTimeout)
	if !permTurn(r, 2, permTurnTimeout) {
		t.Error("the turn did not end after deny")
	}
	if _, err := os.Stat(filepath.Join(r.dir, adapterDenied)); err == nil {
		t.Errorf("%s exists after deny", adapterDenied)
	}

	// Normalise.
	kinds := adapterEvents(t, r, a)
	for _, want := range []string{"session_started", "user_prompt", "tool_started", "tool_finished", "turn_finished"} {
		if !kinds[want] {
			t.Errorf("no %s event", want)
		}
	}

	// Resume.
	r.stop()
	starts := len(r.hooks("SessionStart"))
	r.start(adapterArgs(t, a.ResumeCommand(spec), spec)...)
	calls := r.hooks("SessionStart")
	if len(calls) <= starts {
		t.Fatal("no SessionStart after resume")
	}
	resumed, _, err := a.Normalize(agent.HookEvent{Name: "SessionStart", Raw: calls[len(calls)-1].Event})
	if err != nil || len(resumed) != 1 {
		t.Fatalf("Normalize the resumed start: %d events, %v", len(resumed), err)
	}
	var started struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal(resumed[0].Payload, &started); err != nil || started.Source != "resume" {
		t.Errorf("the resumed session started from %q, want resume", started.Source)
	}
}
