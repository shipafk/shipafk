//go:build integration

package integration_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/test/harness"
)

// The path from the agent to the app and back through the real command-line program: the
// test starts what the generated settings file names, with the arguments and the environment
// that the agent gives its hooks. The other tests here speak to the hook endpoint themselves
// and so do not notice when the file names a program without the hook command.

// buildHookProgram builds the command-line program beside this test binary, which is the
// daemon here: that is where the daemon expects it.
func buildHookProgram(t *testing.T) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := brand.CLIBinary
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	out := filepath.Join(filepath.Dir(exe), name)
	cmd := exec.Command("go", "build", "-o", out, "./cmd/cli")
	cmd.Dir = testkit.RepoRoot(t)
	if text, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/cli: %v\n%s", err, text)
	}
	t.Cleanup(func() { _ = os.Remove(out) })
}

// hookRig starts a daemon with the session and approval modules and returns it with its
// home folder.
func hookRig(t *testing.T) (*harness.Rig, string) {
	t.Helper()
	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp" // short enough for a Unix socket
	}
	home, err := os.MkdirTemp(root, "hk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	cfg, err := json.Marshal(map[string]any{"features": []feature.Key{feature.Agent, feature.Sessions}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(l.Config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	return harness.Start(agentTB{t, home}, harness.Options{Modules: []daemon.Module{
		agentModule(t, daemon.OrderTerminal), agentModule(t, daemon.OrderAgent), agentModule(t, daemon.OrderHook),
		agentModule(t, daemon.OrderSession), agentModule(t, daemon.OrderApproval),
	}}), home
}

// agentHooks runs the hooks of one session as the agent does.
type agentHooks struct {
	home, token string
	settings    struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
}

// run starts the command that is registered for the event and returns what it prints. It may
// run on any goroutine.
func (a *agentHooks) run(name string, event map[string]any) (string, error) {
	groups := a.settings.Hooks[name]
	if len(groups) != 1 || len(groups[0].Hooks) != 1 {
		return "", fmt.Errorf("%s has not exactly one hook", name)
	}
	event["hook_event_name"] = name
	stdin, err := json.Marshal(event)
	if err != nil {
		return "", err
	}
	hook := groups[0].Hooks[0]
	cmd := exec.Command(hook.Command, hook.Args...)
	// An empty variable is as good as none for the layout, which then follows from the home
	// folder as the daemon's does.
	cmd.Env = append(os.Environ(), "HOME="+a.home, "USERPROFILE="+a.home, "XDG_DATA_HOME=", "LOCALAPPDATA=", "USERNAME=",
		brand.EnvPrefix+"HOOK_TOKEN="+a.token, brand.EnvPrefix+"HOOK_DEBUG=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	if stderr.Len() > 0 {
		return "", errors.New(name + ": " + strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func TestF15_aQuestionIsAnsweredThroughTheRealHookCommand(t *testing.T) {
	buildHookProgram(t)
	m := agentManifest(t)
	stubs := harness.NewStubs(t)
	stubs.Install()
	tokenFile := filepath.Join(t.TempDir(), "token")
	approvalStub(t, stubs.Dir, m.Detect.Command[0], tokenFile)

	r, home := hookRig(t)
	owner := r.PairOwner(t)
	addProject(t, r)

	var started sessionInfo
	sessionOK(t, owner.Client, "session.start", sessionStart(nil, "main"), &started)
	id := started.Session.ID
	hooks := &agentHooks{home: home}
	for deadline := time.Now().Add(sessionWait); hooks.token == ""; time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(tokenFile); err == nil {
			hooks.token = strings.TrimSpace(string(b))
		}
		if hooks.token == "" && time.Now().After(deadline) {
			t.Fatal("the agent did not start")
		}
	}
	r.Secrets.Add(t, "hook token", hooks.token)
	settings, err := os.ReadFile(filepath.Join(r.Layout.Data, "sessions", id, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(settings, &hooks.settings); err != nil {
		t.Fatal(err)
	}

	if out, err := hooks.run("SessionStart", map[string]any{"source": "startup"}); err != nil || out != "{}" {
		t.Fatalf("SessionStart printed %q, %v", out, err)
	}
	waitSession(t, owner.Client, id, "awaiting_input")

	questions := []any{
		map[string]any{
			"question": "Which color?", "header": "Color", "multiSelect": false,
			"options": []any{map[string]any{"label": "Amber", "description": "warm"}, map[string]any{"label": "Teal", "description": "cool"}},
		},
		map[string]any{
			"question": "Which sizes?", "header": "Size", "multiSelect": true,
			"options": []any{map[string]any{"label": "S"}, map[string]any{"label": "M"}, map[string]any{"label": "L"}},
		},
	}
	type printed struct {
		out string
		err error
	}
	reply := make(chan printed, 1)
	go func() {
		out, err := hooks.run("PermissionRequest", map[string]any{
			"tool_name": "AskUserQuestion", "tool_input": map[string]any{"questions": questions},
		})
		reply <- printed{out, err}
	}()

	waitSession(t, owner.Client, id, "awaiting_approval")
	var waiting struct {
		Session struct {
			PendingApproval *string `json:"pending_approval"`
		} `json:"session"`
	}
	sessionOK(t, owner.Client, "session.get", map[string]any{"session_id": id}, &waiting)
	if waiting.Session.PendingApproval == nil {
		t.Fatal("the session has no pending approval")
	}
	approval := *waiting.Session.PendingApproval

	sessionRefused(t, owner.Client, "approval.decide", map[string]any{"approval_id": approval, "decision": "allow"}, "invalid_argument")
	var decided struct {
		State string `json:"state"`
	}
	sessionOK(t, owner.Client, "approval.decide", map[string]any{
		"approval_id": approval, "decision": "allow",
		"input": map[string]any{"answers": []any{
			map[string]any{"options": []int{1}}, map[string]any{"options": []int{0, 2}, "other": "XXL"},
		}},
	}, &decided)
	if decided.State != "allowed" {
		t.Errorf("state %q", decided.State)
	}

	var got printed
	select {
	case got = <-reply:
	case <-time.After(sessionWait):
		t.Fatal("the hook command did not end")
	}
	if got.err != nil {
		t.Fatal(got.err)
	}
	var answer struct {
		HookSpecificOutput struct {
			HookEventName string `json:"hookEventName"`
			Decision      struct {
				Behavior     string         `json:"behavior"`
				UpdatedInput map[string]any `json:"updatedInput"`
			} `json:"decision"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(got.out), &answer); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"questions": questions,
		"answers":   map[string]any{"Which color?": "Teal", "Which sizes?": "S, L, XXL"},
	}
	out := answer.HookSpecificOutput
	if out.HookEventName != "PermissionRequest" || out.Decision.Behavior != "allow" || !reflect.DeepEqual(out.Decision.UpdatedInput, want) {
		t.Errorf("the agent was told %s", got.out)
	}
	waitSession(t, owner.Client, id, "working")

	var page struct {
		Events []struct {
			Kind string `json:"kind"`
		} `json:"events"`
	}
	sessionOK(t, owner.Client, "session.events", map[string]any{"session_id": id, "after_seq": 0, "limit": 100}, &page)
	var kinds []string
	for _, e := range page.Events {
		kinds = append(kinds, e.Kind)
	}
	for _, want := range []string{"session_started", "approval_requested", "approval_resolved"} {
		if !slices.Contains(kinds, want) {
			t.Errorf("no %s event in %v", want, kinds)
		}
	}
}
