//go:build integration && !windows

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/cli"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// F-24 AC1 and AC3 (slice S57) end to end: the real daemon in process (S60 harness) with the
// terminal, integration and control modules, real PTYs and real stub tools on PATH. The
// integration manifest is a folder written into <data>/integrations AFTER the daemon
// started (the repo integrations/ directory is embedded and cannot reload): no rebuild, no
// Go file modified. Unix only (sh stubs); the Windows stubs belong to the Windows runs.

const wait = harness.Wait

// shortTB gives the harness a short temp dir: the control socket path must stay under the
// sun_path limit, and test names make t.TempDir() long.
type shortTB struct {
	testing.TB
	dir string
}

func (s shortTB) TempDir() string { return s.dir }

const stubTool = "stubtool"

func manifestDoc(extraInstall string) string {
	return fmt.Sprintf(`{"schema":1,"id":%q,"name":"Stub Tool","category":"cloud",
 %s
 "auth":{"scope":["member"],
  "methods":[{"id":"interactive","type":"pty","command":["stublogin"]}],
  "status":{"command":["stubstatus"],"ok_exit":0,"identity_regex":"account (\\S+)"},
  "logout":{"command":["stublogout"]}},
 "env":{"STUB_CONFIG_DIR":"${member_dir}/stub"}}`, stubTool, extraInstall)
}

const secretDoc = `{"schema":1,"id":"stubsecret","name":"Stub Secret","category":"cloud",
 "auth":{"scope":["member"],"methods":[
  {"id":"token","type":"secret","fields":[{"key":"STUB_TOKEN","label":"API token","secret":true}]}],
  "status":{"command":["stubstatus"],"ok_exit":0}}}`

type rig struct {
	*harness.Rig
	stubs *harness.Stubs
	home  string
}

func script(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func module(t *testing.T, order int) daemon.Module {
	t.Helper()
	for _, m := range daemon.Registered() {
		if m.Order == order {
			return m
		}
	}
	t.Fatalf("no daemon module registered at order %d", order)
	return daemon.Module{}
}

func start(t *testing.T) *rig {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "f24")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home) // the CLI derives its control socket from it, as the harness layout does
	t.Setenv("XDG_DATA_HOME", "")
	stubs := harness.NewStubs(t)
	// The install stub prints each argument on its own line, then waits for a line.
	script(t, stubs.Dir, "stubinstall", `for a in "$@"; do printf 'ARG[%s]\n' "$a"; done
echo READY
read line
`)
	// The login stub prints the config dir it sees, waits, then signs in under that dir.
	script(t, stubs.Dir, "stublogin", `echo "STUBCFG=$STUB_CONFIG_DIR"
echo READY
read line
mkdir -p "$STUB_CONFIG_DIR" && echo octocat > "$STUB_CONFIG_DIR/user"
`)
	script(t, stubs.Dir, "stubstatus", `if [ -s "$STUB_CONFIG_DIR/user" ]; then echo "Logged in to example account $(cat "$STUB_CONFIG_DIR/user")"; exit 0; fi
echo "not signed in" >&2
exit 1
`)
	stubs.Add("stublogout", testkit.StubSpec{})
	stubs.Install()
	r := harness.Start(shortTB{t, home}, harness.Options{Modules: []daemon.Module{
		module(t, daemon.OrderTerminal), module(t, daemon.OrderIntegration), module(t, daemon.OrderCtl),
	}})
	return &rig{Rig: r, stubs: stubs, home: home}
}

// addManifest writes <data>/integrations/<id>/integration.json owner-only while the daemon runs.
func (r *rig) addManifest(t *testing.T, id, doc string) {
	t.Helper()
	root := filepath.Join(r.Layout.Data, "integrations")
	dir := filepath.Join(root, id)
	for _, d := range []string{root, dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "integration.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runCLI(t *testing.T, args ...string) (string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	code := cli.Main(args, &out, &errb)
	if code != 0 {
		t.Logf("cli %v exit %d: %s", args, code, errb.String())
	}
	return out.String(), code
}

type row struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Status   string  `json:"status"`
	Identity *string `json:"identity"`
	Scope    string  `json:"scope"`
}

func call(t *testing.T, c *client.Client, method string, params any) (json.RawMessage, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, nil)
	var ce *client.CallError
	if errors.As(err, &ce) {
		return nil, ce.DataCode
	}
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return raw, ""
}

func rowOf(t *testing.T, c *client.Client, id string) (row, bool) {
	t.Helper()
	raw, code := call(t, c, "integration.list", map[string]any{})
	if code != "" {
		t.Fatalf("integration.list: %s", code)
	}
	var res struct {
		Integrations []row `json:"integrations"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	for _, r := range res.Integrations {
		if r.ID == id {
			return r, true
		}
	}
	return row{}, false
}

func terminalID(t *testing.T, raw json.RawMessage, code string) string {
	t.Helper()
	var res struct {
		TerminalID string `json:"terminal_id"`
	}
	if code != "" || json.Unmarshal(raw, &res) != nil || res.TerminalID == "" {
		t.Fatalf("no terminal_id (code %q): %s", code, raw)
	}
	return res.TerminalID
}

// session is one attached terminal channel.
type session struct {
	t   *testing.T
	ch  *client.Channel
	buf []byte
}

func attach(t *testing.T, c *client.Client, tid string) *session {
	t.Helper()
	if _, code := call(t, c, "terminal.attach", map[string]any{"terminal_id": tid, "cols": 80, "rows": 24, "replay": true}); code != "" {
		t.Fatalf("terminal.attach: %s", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	ch, err := c.OpenChannel(ctx, "terminal", tid)
	if err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	return &session{t: t, ch: ch}
}

// until reads until the output holds want. Failures name byte counts only.
func (s *session) until(want string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for !bytes.Contains(s.buf, []byte(want)) {
		p, err := s.ch.Read(ctx)
		if err != nil {
			s.t.Fatalf("terminal channel ended (%v) after %d bytes, without %q", err, len(s.buf), want)
		}
		s.buf = append(s.buf, p...)
	}
}

// finish sends a line so the stub proceeds, then reads until the channel ends (the tool exited).
func (s *session) finish() {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := s.ch.Write(ctx, []byte("\n")); err != nil {
		s.t.Fatalf("write: %v", err)
	}
	for {
		p, err := s.ch.Read(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			s.t.Fatalf("terminal channel ended with %v, want a normal end", err)
		}
		s.buf = append(s.buf, p...)
	}
}

func waitNote(t *testing.T, c *client.Client, status string) {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case n, ok := <-c.Notifications():
			if !ok {
				t.Fatal("notifications ended")
			}
			var p struct {
				ID, Status string
			}
			if n.Method == "integration.updated" && json.Unmarshal(n.Params, &p) == nil && strings.EqualFold(p.ID, stubTool) && p.Status == status {
				return
			}
		case <-timer.C:
			t.Fatalf("no integration.updated with status %q within %s", status, wait)
		}
	}
}

func TestF24_A1_newFolderManifestReloadAppearsInListInstallConnectStatusWork(t *testing.T) {
	r := start(t)
	owner := r.PairOwner(t)
	c := owner.Client
	hostile := filepath.Join(r.stubs.Dir, "pwned")
	arg := "$(touch " + hostile + "); echo hi | cat"

	if _, ok := rowOf(t, c, stubTool); ok {
		t.Fatal("the stub integration is listed before its folder exists")
	}
	install := fmt.Sprintf(`"install":{%q:{"command":["stubinstall","--note",%q]}},`, runtime.GOOS, arg)
	r.addManifest(t, stubTool, manifestDoc(install))
	if out, _ := runCLI(t, "integration", "list"); strings.Contains(out, stubTool) {
		t.Fatalf("integration list shows the new folder before a reload:\n%s", out)
	}
	if _, code := runCLI(t, "integration", "reload"); code != 0 {
		t.Fatalf("integration reload exited %d", code)
	}
	if out, _ := runCLI(t, "integration", "list"); !strings.Contains(out, stubTool) || !strings.Contains(out, "Stub Tool") {
		t.Fatalf("integration list after reload does not show the new manifest:\n%s", out)
	}
	rw, ok := rowOf(t, c, stubTool)
	if !ok || rw.Name != "Stub Tool" || rw.Status != "installed" || rw.Scope != "member" {
		t.Fatalf("row after reload = %+v (found %v), want an installed member row named Stub Tool", rw, ok)
	}

	// install: a login terminal that runs the manifest argv, never through a shell.
	raw, code := call(t, c, "integration.install", map[string]any{"id": stubTool})
	tid := terminalID(t, raw, code)
	list, _ := call(t, c, "terminal.list", map[string]any{"project_id": nil})
	var tl struct {
		Terminals []struct{ ID, Kind string } `json:"terminals"`
	}
	if err := json.Unmarshal(list, &tl); err != nil {
		t.Fatal(err)
	}
	var kind string
	for _, x := range tl.Terminals {
		if x.ID == tid {
			kind = x.Kind
		}
	}
	if kind != "login" {
		t.Fatalf("install terminal kind %q, want login", kind)
	}
	s := attach(t, c, tid)
	s.until("READY")
	if !strings.Contains(string(s.buf), "ARG[--note]") || !strings.Contains(string(s.buf), "ARG["+arg+"]") {
		t.Fatalf("the stub did not receive its arguments verbatim (%d bytes of output)", len(s.buf))
	}
	s.finish()
	if _, err := os.Stat(hostile); err == nil {
		t.Fatal("a shell metacharacter in the install command was interpreted")
	}

	// connect.start: a login terminal with the member env; the exit turns the row connected.
	raw, code = call(t, c, "integration.connect.start", map[string]any{"id": stubTool, "method": "interactive"})
	s = attach(t, c, terminalID(t, raw, code))
	want := filepath.Join(r.Layout.Data, "members", owner.MemberID, "stub")
	s.until("STUBCFG=" + want)
	s.finish()
	waitNote(t, c, "connected")
	rw, _ = rowOf(t, c, stubTool)
	if rw.Status != "connected" || rw.Identity == nil || *rw.Identity != "octocat" {
		t.Fatalf("row after sign-in = %+v, want connected as octocat", rw)
	}
}

func TestF24_A3_memberEnvIsolation(t *testing.T) {
	r := start(t)
	a := r.PairOwner(t)
	b := r.PairMember(t, "member")
	r.addManifest(t, stubTool, manifestDoc(""))
	r.addManifest(t, "stubsecret", secretDoc)
	if _, code := runCLI(t, "integration", "reload"); code != 0 {
		t.Fatalf("integration reload exited %d", code)
	}
	dirA := filepath.Join(r.Layout.Data, "members", a.MemberID, "stub")
	dirB := filepath.Join(r.Layout.Data, "members", b.MemberID, "stub")

	// A signs in; the terminal of A sees A's config dir and nothing of B's.
	raw, code := call(t, a.Client, "integration.connect.start", map[string]any{"id": stubTool, "method": "interactive"})
	sa := attach(t, a.Client, terminalID(t, raw, code))
	sa.until("STUBCFG=" + dirA)
	if strings.Contains(string(sa.buf), b.MemberID) {
		t.Fatal("member A's terminal sees member B's directory")
	}
	sa.finish()
	waitNote(t, a.Client, "connected")

	// B's terminal sees B's dir only, and B is not signed in: A's sign-in is not B's.
	raw, code = call(t, b.Client, "integration.connect.start", map[string]any{"id": stubTool, "method": "interactive"})
	sb := attach(t, b.Client, terminalID(t, raw, code))
	sb.until("STUBCFG=" + dirB)
	if strings.Contains(string(sb.buf), a.MemberID) {
		t.Fatal("member B's terminal sees member A's directory")
	}
	if rb, ok := rowOf(t, b.Client, stubTool); !ok || rb.Status == "connected" {
		t.Fatalf("member B's row = %+v (found %v) while only member A signed in", rb, ok)
	}
	if ra, ok := rowOf(t, a.Client, stubTool); !ok || ra.Status != "connected" {
		t.Fatalf("member A's row = %+v (found %v), want connected", ra, ok)
	}
	sb.finish()
	waitNote(t, b.Client, "connected")

	// A secret method answers failed_precondition until M5, over the wire.
	if _, code := call(t, a.Client, "integration.connect.start", map[string]any{"id": "stubsecret", "method": "token"}); code != "failed_precondition" {
		t.Fatalf("connect.start of a secret method: code %q, want failed_precondition", code)
	}
	// A viewer cannot connect.
	v := r.PairMember(t, "viewer")
	if _, code := call(t, v.Client, "integration.connect.start", map[string]any{"id": stubTool, "method": "interactive"}); code != "permission_denied" {
		t.Fatalf("a viewer's connect.start: code %q, want permission_denied", code)
	}
}
