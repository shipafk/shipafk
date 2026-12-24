//go:build integration

package integration_test

import (
	"bufio"
	"crypto/ecdh"
	"crypto/hpke"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/push/pushtest"
	"github.com/shipafk/shipafk/test/harness"
)

// The whole path of an approval on the real daemon with the real adapter: a stub of the
// agent's program, its permission hook as the hook command sends it, the push at a fake
// gateway, the decision from a second device and the tool that goes on.

const approvalCommand = "deploy --password approval-command-text"

// approvalRig starts a daemon with the session and approval modules, and a push sender that
// talks to gw in the place of the real one.
func approvalRig(t *testing.T, gw *pushtest.Gateway) *harness.Rig {
	t.Helper()
	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp" // short enough for a Unix socket
	}
	home, err := os.MkdirTemp(root, "ap")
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
	sender := daemon.Module{Name: "push-fake", Order: daemon.OrderPush, Init: func(d *daemon.Deps) error {
		db, ok1 := daemon.Lookup[*sql.DB](d)
		srv, ok2 := daemon.Lookup[*identity.Server](d)
		if !ok1 || !ok2 {
			return errors.New("the core module does not provide its services")
		}
		n, err := push.NewNotifier(push.NotifierConfig{
			DB: db, Server: srv, Clock: clock.Real{}, Logger: d.Log, GatewayURL: gw.URL, RootCAs: gw.RootCAs(),
		})
		if err != nil {
			return err
		}
		d.OnStop(n.Close)
		return daemon.Provide(d, n)
	}}
	return harness.Start(agentTB{t, home}, harness.Options{Modules: []daemon.Module{
		agentModule(t, daemon.OrderTerminal), agentModule(t, daemon.OrderAgent), agentModule(t, daemon.OrderHook),
		agentModule(t, daemon.OrderSession), agentModule(t, daemon.OrderApproval), sender,
	}})
}

// approvalStub writes the agent's program: a version, a signed-in status, and otherwise a
// process that leaves its hook token in tokenFile and reads until it is stopped.
func approvalStub(t *testing.T, dir, name, tokenFile string) {
	t.Helper()
	variable, part := brand.EnvPrefix+"HOOK_TOKEN", tokenFile+".part"
	file, body := name, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"--version) echo 99.0.0 ;;\n"+
		"auth) echo '{\"email\":\"owner@example.com\"}' ;;\n"+
		"*) printf %s \"$"+variable+"\" > '"+part+"' && mv '"+part+"' '"+tokenFile+"'; exec cat >/dev/null ;;\n"+
		"esac\n"
	if runtime.GOOS == "windows" {
		file, body = name+".cmd", "@echo off\r\n"+
			"if \"%1\"==\"--version\" (echo 99.0.0& exit /b 0)\r\n"+
			"if \"%1\"==\"auth\" (echo {\"email\":\"owner@example.com\"}& exit /b 0)\r\n"+
			">\""+part+"\" echo %"+variable+"%\r\n"+
			"move /y \""+part+"\" \""+tokenFile+"\" >nul\r\n"+
			":read\r\n"+
			"set /p line=\r\n"+
			"goto read\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// sendHook sends one event to the hook endpoint as the hook command does and returns the
// reply. It may run on any goroutine.
func sendHook(endpoint, token, sessionID string, event map[string]any) (string, error) {
	local, err := platform.CurrentLocal()
	if err != nil {
		return "", err
	}
	line, err := json.Marshal(map[string]any{"token": token, "session_id": sessionID, "event": event})
	if err != nil {
		return "", err
	}
	c, err := local.Dial(endpoint)
	if err != nil {
		return "", err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(sessionWait)); err != nil {
		return "", err
	}
	if _, err := c.Write(append(line, '\n')); err != nil {
		return "", err
	}
	return bufio.NewReader(c).ReadString('\n')
}

type gatewayPush struct {
	PushRegID string `json:"push_reg_id"`
	Kind      string `json:"kind"`
	Category  string `json:"category"`
	Collapse  string `json:"collapse"`
	Sealed    []byte `json:"sealed"`
}

// waitPushes waits until the gateway has n requests and returns them. None of them may hold
// the command in clear.
func waitPushes(t *testing.T, gw *pushtest.Gateway, n int) []gatewayPush {
	t.Helper()
	for deadline := time.Now().Add(sessionWait); len(gw.Requests()) < n; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d requests at the gateway, want %d", len(gw.Requests()), n)
		}
	}
	var out []gatewayPush
	for _, q := range gw.Requests() {
		if strings.Contains(string(q.Body), "approval-command-text") {
			t.Fatal("the gateway received the command")
		}
		var p gatewayPush
		if err := json.Unmarshal(q.Body, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// openPush reads a notification as its device does (PROTOCOL.md 11.2).
func openPush(t *testing.T, serverID string, d *harness.Device, sealed []byte) []byte {
	t.Helper()
	private, err := ecdh.X25519().NewPrivateKey(d.Key.Private)
	if err != nil {
		t.Fatal(err)
	}
	k, err := hpke.NewDHKEMPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) < 32 {
		t.Fatal("the sealed notification is too short")
	}
	r, err := hpke.NewRecipient(sealed[:32], k, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), []byte("push/1"))
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := r.Open(append([]byte(serverID), d.Key.Public...), sealed[32:])
	if err != nil {
		t.Fatal("the notification does not open with the device's key")
	}
	return plaintext
}

func TestF15_anApprovalGoesFromTheHookToAPushAndASecondDeviceAllowsIt(t *testing.T) {
	m := agentManifest(t)
	stubs := harness.NewStubs(t)
	stubs.Install()
	tokenFile := filepath.Join(t.TempDir(), "token")
	approvalStub(t, stubs.Dir, m.Detect.Command[0], tokenFile)

	gw := pushtest.New(t, clock.Real{})
	r := approvalRig(t, gw)
	owner := r.PairOwner(t)
	second := r.PairDevice(t, owner)
	devices := map[string]*harness.Device{
		"pr_01J0000000000000000000004A": owner,
		"pr_01J0000000000000000000004B": second,
	}
	for reg, d := range devices {
		if _, err := r.DB.Exec(`UPDATE devices SET push_reg_id = ? WHERE id = ?`, reg, d.DeviceID); err != nil {
			t.Fatal(err)
		}
		gw.Register(reg, r.Server.SignPublic())
	}
	addProject(t, r)

	var started sessionInfo
	sessionOK(t, owner.Client, "session.start", sessionStart(nil, "main"), &started)
	id := started.Session.ID
	var token string
	for deadline := time.Now().Add(sessionWait); token == ""; time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(tokenFile); err == nil {
			token = strings.TrimSpace(string(b))
		}
		if token == "" && time.Now().After(deadline) {
			t.Fatal("the agent did not start")
		}
	}
	r.Secrets.Add(t, "hook token", token)

	endpoint := r.Layout.Hook
	hook := func(event map[string]any) {
		t.Helper()
		if _, err := sendHook(endpoint, token, id, event); err != nil {
			t.Fatal(err)
		}
	}
	hook(map[string]any{"hook_event_name": "SessionStart", "source": "startup"})
	waitSession(t, owner.Client, id, "awaiting_input")

	type answered struct {
		reply string
		err   error
	}
	reply := make(chan answered, 1)
	input := map[string]any{"command": approvalCommand}
	go func() {
		out, err := sendHook(endpoint, token, id, map[string]any{
			"hook_event_name": "PermissionRequest", "tool_name": "Bash", "tool_input": input,
		})
		reply <- answered{out, err}
	}()

	alerts := waitPushes(t, gw, 2)
	var waiting struct {
		Session struct {
			State           string  `json:"state"`
			PendingApproval *string `json:"pending_approval"`
		} `json:"session"`
	}
	sessionOK(t, second.Client, "session.get", map[string]any{"session_id": id}, &waiting)
	if waiting.Session.State != "awaiting_approval" || waiting.Session.PendingApproval == nil {
		t.Fatalf("the session is %s, or has no pending approval", waiting.Session.State)
	}
	approval := *waiting.Session.PendingApproval

	var reached []string
	for _, p := range alerts {
		d := devices[p.PushRegID]
		if d == nil || p.Kind != "alert" || p.Category != "approval" || p.Collapse != approval {
			t.Fatalf("push: kind %q, category %q, collapse %q", p.Kind, p.Category, p.Collapse)
		}
		reached = append(reached, p.PushRegID)
		plaintext := openPush(t, r.Server.ID(), d, p.Sealed)
		if strings.Contains(string(plaintext), "approval-command-text") {
			t.Fatal("the notification holds the command")
		}
		var content struct {
			Title string            `json:"title"`
			Body  string            `json:"body"`
			IDs   map[string]string `json:"ids"`
		}
		if err := json.Unmarshal(plaintext, &content); err != nil {
			t.Fatal(err)
		}
		if content.Title != "whole daemon" || content.Body != "Bash needs your approval in P." ||
			content.IDs["session_id"] != id || content.IDs["approval_id"] != approval {
			t.Errorf("title %q, body %q, ids %v", content.Title, content.Body, content.IDs)
		}
	}
	slices.Sort(reached)
	if len(slices.Compact(reached)) != 2 {
		t.Error("want one push for each device")
	}

	var decided struct {
		State string `json:"state"`
	}
	sessionOK(t, second.Client, "approval.decide", map[string]any{"approval_id": approval, "decision": "allow"}, &decided)
	if decided.State != "allowed" {
		t.Errorf("state %q", decided.State)
	}
	select {
	case got := <-reply:
		if got.err != nil || !strings.Contains(got.reply, `"behavior":"allow"`) {
			t.Fatalf("the hook was not told to allow: %v", got.err)
		}
	case <-time.After(sessionWait):
		t.Fatal("the hook got no reply")
	}
	waitSession(t, owner.Client, id, "working")

	// The answered notification is removed from both devices.
	var withdrawn []string
	for _, p := range waitPushes(t, gw, 4)[2:] {
		if p.Kind != "withdraw" || p.Collapse != approval {
			t.Errorf("after the decision: kind %q, collapse %q", p.Kind, p.Collapse)
		}
		withdrawn = append(withdrawn, p.PushRegID)
	}
	slices.Sort(withdrawn)
	if !slices.Equal(withdrawn, reached) {
		t.Errorf("withdrawn from %v", withdrawn)
	}

	// The tool goes on.
	hook(map[string]any{"hook_event_name": "PreToolUse", "tool_use_id": "t1", "tool_name": "Bash", "tool_input": input})
	hook(map[string]any{"hook_event_name": "PostToolUse", "tool_use_id": "t1", "tool_name": "Bash"})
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
	for _, want := range []string{"approval_requested", "approval_resolved", "tool_started", "tool_finished"} {
		if !slices.Contains(kinds, want) {
			t.Errorf("no %s event in %v", want, kinds)
		}
	}
}
