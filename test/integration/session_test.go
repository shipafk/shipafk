//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// The session methods of the real daemon with the real adapter, against a stub of the
// agent's program on PATH. The stub only says that it has started; it sends no other hook.
// The program's name and the agent id are read from the bundled manifest at run time.

const (
	sessionProject = "01J0000000000000000000000P"
	sessionWait    = 30 * time.Second
)

// sessionRig starts a daemon with the session module and the given features, on a data
// folder short enough for a Unix socket.
func sessionRig(t *testing.T, features ...feature.Key) *harness.Rig {
	t.Helper()
	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp"
	}
	home, err := os.MkdirTemp(root, "se")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	cfg, err := json.Marshal(map[string]any{"features": append([]feature.Key{}, features...)})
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
		agentModule(t, daemon.OrderTerminal), agentModule(t, daemon.OrderAgent),
		agentModule(t, daemon.OrderHook), agentModule(t, daemon.OrderSession),
	}})
}

func sessionGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	pre := []string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}
	cmd := exec.Command("git", append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// addProject stores a project whose main checkout is a new repository with one commit.
func addProject(t *testing.T, r *harness.Rig) {
	t.Helper()
	dir := t.TempDir()
	sessionGit(t, dir, "init", "-b", "main")
	sessionGit(t, dir, "commit", "--allow-empty", "-m", "first")
	if _, err := r.DB.Exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at)
		VALUES (?, 'p', 'P', ?, 'main', 1)`, sessionProject, dir); err != nil {
		t.Fatal(err)
	}
}

// sessionStub writes the agent's program: a version, a signed-in status, and otherwise a
// process that reads what is typed until it is stopped. Each of those leaves its session id
// and hook token in a file, and the start hook is sent for it to the endpoint.
func sessionStub(t *testing.T, dir, name, endpoint string) {
	t.Helper()
	starts := t.TempDir()
	token := brand.EnvPrefix + "HOOK_TOKEN"
	file, body := name, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"--version) echo 99.0.0; exit 0 ;;\n"+
		"auth) echo '{\"email\":\"owner@example.com\"}'; exit 0 ;;\n"+
		"esac\n"+
		"f='"+starts+"'/$$\n"+
		"echo \"$2 $"+token+"\" > \"$f.part\" && mv \"$f.part\" \"$f.start\"\n"+
		"exec cat >/dev/null\n"
	if runtime.GOOS == "windows" {
		file, body = name+".cmd", "@echo off\r\n"+
			"if \"%1\"==\"--version\" (echo 99.0.0& exit /b 0)\r\n"+
			"if \"%1\"==\"auth\" (echo {\"email\":\"owner@example.com\"}& exit /b 0)\r\n"+
			"set f="+starts+"\\%RANDOM%%RANDOM%\r\n"+
			"echo %2 %"+token+"%> \"%f%.part\"\r\n"+
			"move /y \"%f%.part\" \"%f%.start\" >nul\r\n"+
			":read\r\n"+
			"set /p line=\r\n"+
			"goto read\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop); <-stopped })
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			files, _ := filepath.Glob(filepath.Join(starts, "*.start"))
			for _, f := range files {
				b, err := os.ReadFile(f)
				who := strings.Fields(string(b))
				if err != nil || len(who) != 2 {
					continue
				}
				_ = os.Remove(f)
				// The daemon may have been stopped meanwhile; the test sees that itself.
				_, _ = sendHook(endpoint, who[1], who[0], map[string]any{"hook_event_name": "SessionStart", "source": "startup"})
			}
		}
	}()
}

func sessionCall(c *client.Client, method string, params any) (json.RawMessage, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionWait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, nil)
	var refused *client.CallError
	if errors.As(err, &refused) {
		return nil, refused.DataCode, nil
	}
	return raw, "", err
}

func sessionOK(t *testing.T, c *client.Client, method string, params any, into any) {
	t.Helper()
	raw, code, err := sessionCall(c, method, params)
	if err != nil || code != "" {
		t.Fatalf("%s: code %q, error %v", method, code, err)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
}

func sessionRefused(t *testing.T, c *client.Client, method string, params any, want string) {
	t.Helper()
	_, code, err := sessionCall(c, method, params)
	if err != nil || code != want {
		t.Errorf("%s: code %q, error %v, want code %q", method, code, err, want)
	}
}

func sessionStart(prompt, base any) map[string]any {
	return map[string]any{
		"project_id": sessionProject, "name": "whole daemon", "isolated": true,
		"base_branch": base, "permission_mode": nil, "model": nil, "prompt": prompt,
	}
}

type sessionInfo struct {
	Session struct {
		ID         string  `json:"id"`
		State      string  `json:"state"`
		Branch     *string `json:"branch"`
		TerminalID *string `json:"terminal_id"`
	} `json:"session"`
}

func waitSession(t *testing.T, c *client.Client, id, want string) sessionInfo {
	t.Helper()
	for deadline := time.Now().Add(sessionWait); ; time.Sleep(100 * time.Millisecond) {
		var got sessionInfo
		sessionOK(t, c, "session.get", map[string]any{"session_id": id}, &got)
		if got.Session.State == want {
			return got
		}
		if got.Session.State == "failed" || time.Now().After(deadline) {
			t.Fatalf("the session is %s, want %s", got.Session.State, want)
		}
	}
}

func TestF13_aWholeDaemonStartsPromptsInterruptsAndEndsASession(t *testing.T) {
	m := agentManifest(t)
	stubs := harness.NewStubs(t)
	stubs.Install()
	r := sessionRig(t, feature.Agent, feature.Sessions)
	sessionStub(t, stubs.Dir, m.Detect.Command[0], r.Layout.Hook)
	owner := r.PairOwner(t)
	addProject(t, r)
	c := owner.Client

	sessionRefused(t, c, "session.start", sessionStart(nil, "no-such-branch"), "invalid_argument")

	var started sessionInfo
	sessionOK(t, c, "session.start", sessionStart(nil, "main"), &started)
	if started.Session.State != "starting" {
		t.Fatalf("session.start answered state %s", started.Session.State)
	}
	id := started.Session.ID
	idle := waitSession(t, c, id, "awaiting_input")
	if idle.Session.Branch == nil || idle.Session.TerminalID == nil {
		t.Fatal("the session has no branch or no terminal")
	}

	var prompted struct {
		Seq int64 `json:"seq"`
	}
	sessionOK(t, c, "session.prompt", map[string]any{"session_id": id, "text": "go on", "attachments": []string{}}, &prompted)
	if prompted.Seq < 1 {
		t.Errorf("seq = %d", prompted.Seq)
	}
	// The stub agent calls no hook for it. A prompt that it never confirmed does not make the session work.
	waitSession(t, c, id, "awaiting_input")

	var state struct {
		State string `json:"state"`
	}
	sessionOK(t, c, "session.interrupt", map[string]any{"session_id": id}, &state)
	if state.State != "awaiting_input" {
		t.Errorf("after interrupt: %s", state.State)
	}
	sessionOK(t, c, "session.end", map[string]any{"session_id": id}, &state)
	if state.State != "ended" {
		t.Errorf("after end: %s", state.State)
	}

	var list struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	sessionOK(t, c, "session.list", map[string]any{"project_id": nil, "states": []string{"ended"}}, &list)
	if len(list.Sessions) != 1 || list.Sessions[0].ID != id {
		t.Errorf("%d ended sessions listed", len(list.Sessions))
	}
}

func TestF12_4_sessionStartWithoutTheAgentIsAgentMissing(t *testing.T) {
	r := sessionRig(t, feature.Agent, feature.Sessions)
	owner := r.PairOwner(t)
	if _, err := r.DB.Exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at)
		VALUES (?, 'p', 'P', ?, 'main', 1)`, sessionProject, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// The program is looked for on PATH and under the home folder: neither has it.
	empty := t.TempDir()
	for _, name := range []string{"PATH", "HOME", "USERPROFILE"} {
		t.Setenv(name, empty)
	}
	sessionRefused(t, owner.Client, "session.start", sessionStart(nil, nil), "agent_missing")
	var n int
	if err := r.DB.QueryRow(`SELECT count(*) FROM sessions`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d session rows (%v)", n, err)
	}
}

func TestF13_withTheSwitchOffEverySessionMethodIsUnavailable(t *testing.T) {
	r := sessionRig(t)
	owner := r.PairOwner(t)
	addProject(t, r)
	const id = "00000000-0000-4000-8000-000000000000"
	if _, err := r.DB.Exec(`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, ?, 'stub-agent', 'old', 'parked', '', 1, 1, 1)`, id, sessionProject, owner.MemberID); err != nil {
		t.Fatal(err)
	}
	one := map[string]any{"session_id": id}
	for method, params := range map[string]map[string]any{
		"session.start":           sessionStart("a task", nil),
		"session.list":            {"project_id": nil, "states": []string{}},
		"session.get":             one,
		"session.prompt":          {"session_id": id, "text": "hi", "attachments": []string{}},
		"session.interrupt":       one,
		"session.end":             one,
		"session.resume":          one,
		"session.rename":          {"session_id": id, "name": "new"},
		"session.worktree.remove": {"session_id": id, "confirm": true},
	} {
		sessionRefused(t, owner.Client, method, params, "unavailable")
	}
	var state string
	var terminals int
	if err := r.DB.QueryRow(`SELECT state, (SELECT count(*) FROM terminals) FROM sessions WHERE id = ?`, id).Scan(&state, &terminals); err != nil {
		t.Fatal(err)
	}
	if state != "parked" || terminals != 0 {
		t.Errorf("state %s with %d terminals", state, terminals)
	}
}
