//go:build !windows

package daemon_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/status/doctor"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
)

// F-24 (slice S56, the recorded widening): the member env the integration module builds
// (S54 EnvProvider) really reaches the terminal manager through the daemon wiring. The
// terminal module is built at OrderTerminal (320), before the integration module at
// OrderIntegration (330), so the hand-over must work whatever the module order. Real
// modules, real sockets, real PTY; the "shell" is a script that prints one env variable of
// the stub tool. S49 and S49b (wire_terminal_channel_test.go) keep running without an
// integration module and must stay green: no env provider means no extra environment.

const (
	s56DaemonID       = "stubint"
	s56DaemonManifest = `{
  "schema": 1,
  "id": "stubint",
  "name": "Stub Integration",
  "category": "cloud",
  "auth": {
    "scope": ["member"],
    "methods": [{"id": "interactive", "type": "pty", "command": ["stubconnect"]}],
    "status": {"command": ["stubstatus"], "ok_exit": 0},
    "logout": {"command": ["stublogout"]}
  },
  "env": {"STUB_CONFIG_DIR": "${member_dir}/stub"}
}`
)

func integrationModule(t *testing.T) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderIntegration {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at OrderIntegration, want exactly 1 (wire_integration.go)", len(found))
	}
	return found[0]
}

// startIntegrationTerminals runs core, member, terminal, integration and the probe
// listener with the fixture manifest in <data>/integrations, pairs the owner and adds one
// project. $SHELL is a script that prints the stub tool's config dir between markers.
func startIntegrationTerminals(t *testing.T) *termRig {
	t.Helper()
	script := filepath.Join(t.TempDir(), "envshell.sh")
	body := "#!/bin/sh\nprintf 'CFG=<%s>END\\n' \"$STUB_CONFIG_DIR\"\nexec cat\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", script)
	push := &fakePush{}
	pm := daemon.Module{Name: "push-fake", Order: daemon.OrderPush, Init: func(d *daemon.Deps) error {
		return daemon.Provide[member.PushRegistrar](d, push)
	}}
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())
	dir := filepath.Join(l.Data, "integrations", s56DaemonID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "integration.json"), []byte(s56DaemonManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &coreRun{t: t, l: l, served: make(chan error, 64)}
	stop := startDaemon(t, coreOpts(l), []daemon.Module{coreModule(t), auditModule(t), memberModule(t), terminalModule(t), integrationModule(t), pm, r.listener()})
	var once sync.Once
	var stopErr error
	r.stop = func() error {
		once.Do(func() { stopErr = stop() })
		return stopErr
	}
	t.Cleanup(func() { _ = r.stop() })
	rig := &pairRig{
		coreRun: r,
		invites: invite.New(invite.Config{DB: r.db, Clock: clock.Real{}}),
		ids:     id.NewGenerator(time.Now),
		secrets: testkit.NewSecrets(),
	}
	tr := &termRig{pairRig: rig, owner: rig.owner(t), project: rig.ids.ULID()}
	if _, err := r.db.Exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,?,?,?,?,?)`,
		tr.project, "proj", "proj", t.TempDir(), "main", time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	return tr
}

// stubConfigDirSeenBy opens a shell terminal for c, reads what the script printed and
// returns the value of STUB_CONFIG_DIR the terminal's process saw.
func (r *termRig) stubConfigDirSeenBy(t *testing.T, c *client.Client) string {
	t.Helper()
	tid := r.openTerminal(t, c)
	attachTerminal(t, c, tid)
	ch := openTermChannel(t, c, tid)
	var buf []byte
	termReadUntil(t, ch, &buf, ">END", "the env print of the terminal")
	s := string(buf)
	i := strings.Index(s, "CFG=<")
	j := strings.Index(s, ">END")
	if i < 0 || j < i {
		t.Fatalf("the terminal printed %d bytes without the env marker", len(buf))
	}
	return s[i+len("CFG=<") : j]
}

// The stub tool's env is set for member A only (a connected row for A, none for B): A's
// terminal gets A's config directory, B's terminal gets none of it.
func TestF24_A3_daemonWiringHandsMemberEnvToTerminals(t *testing.T) {
	r := startIntegrationTerminals(t)
	a := r.owner
	b := r.joinMember(t, "member", "Bob", []string{r.project}, a.res.MemberID)

	st := integration.NewStore(r.db, clock.Real{})
	if err := st.Set(context.Background(), integration.State{
		IntegrationID: s56DaemonID, Scope: integration.ScopeMember, ScopeID: a.res.MemberID,
		Status: integration.StatusConnected, Identity: "octocat",
	}); err != nil {
		t.Fatalf("seed the connected row of member A: %v", err)
	}

	wantA := filepath.Join(r.l.Data, "members", a.res.MemberID, "stub")
	if got := r.stubConfigDirSeenBy(t, a.c()); got != wantA {
		t.Errorf("member A's terminal saw STUB_CONFIG_DIR %q, want %q", got, wantA)
	}
	if got := r.stubConfigDirSeenBy(t, b.c()); got != "" {
		t.Errorf("member B's terminal saw STUB_CONFIG_DIR %q, want it unset (B is not connected)", got)
	}

	// B connects too: B's terminal now gets B's directory, never A's.
	if err := st.Set(context.Background(), integration.State{
		IntegrationID: s56DaemonID, Scope: integration.ScopeMember, ScopeID: b.res.MemberID,
		Status: integration.StatusConnected, Identity: "bob",
	}); err != nil {
		t.Fatalf("seed the connected row of member B: %v", err)
	}
	wantB := filepath.Join(r.l.Data, "members", b.res.MemberID, "stub")
	if got := r.stubConfigDirSeenBy(t, b.c()); got != wantB {
		t.Errorf("member B's terminal saw STUB_CONFIG_DIR %q, want %q", got, wantB)
	}
	if got := r.stubConfigDirSeenBy(t, a.c()); got != wantA {
		t.Errorf("member A's second terminal saw STUB_CONFIG_DIR %q, want still %q", got, wantA)
	}
}

// F-24 / F-05: the agent doctor check is registered in doctor.Default by the daemon
// package (through doctor.Register, iterating internal/agent). On a computer without the
// agent it warns and says what to do. The environment is fake: no network, no real home, no
// real tools, so an agent installed on the test computer is not found either.
func TestF24_doctorAgentCheckRegisteredAndWarnsWithoutTheAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", home)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	getenv := func(string) string { return "" }
	env := doctor.Env{
		GOOS:   runtime.GOOS,
		Layout: platform.Paths(runtime.GOOS, getenv, home),
		Run: func(string, ...string) ([]byte, int, error) {
			return []byte("git version 2.43.0\n"), 0, nil
		},
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
		Get: func(context.Context, string) (*http.Response, error) {
			return nil, errors.New("offline in tests")
		},
		Disk: func(string) (uint64, uint64, error) { return 50 << 30, 100 << 30, nil },
		Now:  time.Now,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var found []doctor.Item
	for _, it := range doctor.Default.Run(ctx, env).Items {
		if it.Name == "agent" {
			found = append(found, it)
		}
	}
	if len(found) != 1 {
		t.Fatalf("doctor.Default ran the %q check %d times, want exactly once (SPEC F-05: doctor checks git, agent, ...)", "agent", len(found))
	}
	if found[0].Level != doctor.Warn || !strings.HasPrefix(found[0].Detail, "not found: ") || found[0].Fix == "" {
		t.Errorf("agent check = %v %q, fix %q, want a warning that names the agent, with a fix", found[0].Level, found[0].Detail, found[0].Fix)
	}
}
