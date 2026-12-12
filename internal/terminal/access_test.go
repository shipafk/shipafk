package terminal_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shipafk/shipafk/internal/terminal"
)

func ids(l []terminal.Info) map[string]bool {
	out := map[string]bool{}
	for _, i := range l {
		out[i.ID] = true
	}
	return out
}

// TestF09_A5_viewerOpenIsPermissionDenied is the manager half of F-09 AC5 (the RPC half,
// through the router with required_role member, is S49): a viewer starts nothing.
func TestF09_A5_viewerOpenIsPermissionDenied(t *testing.T) {
	e := newEnv(t)
	for _, k := range []terminal.Kind{terminal.KindShell, terminal.KindAgent, terminal.KindLogin} {
		if _, err := e.tryOpen("vera", asKind(k)); !errors.Is(err, terminal.ErrPermissionDenied) {
			t.Errorf("viewer Open(%s) = %v, want permission_denied", k, err)
		}
	}
	if n := e.sp.Count(); n != 0 {
		t.Errorf("%d processes started for a viewer", n)
	}
}

// TestF09_B_accessOwnTerminalsReadWrite: the owner of a terminal attaches read-write, of
// every kind, login terminals (no project) included.
func TestF09_B_accessOwnTerminalsReadWrite(t *testing.T) {
	e := newEnv(t)
	for _, k := range []terminal.Kind{terminal.KindShell, terminal.KindAgent, terminal.KindLogin} {
		info, fp := e.open("alice", asKind(k))
		a := e.attach("alice", info.ID, 80, 24, true)
		if a.ReadOnly {
			t.Errorf("kind %s: the owner's attachment is read-only", k)
		}
		if err := a.Write([]byte("x")); err != nil {
			t.Errorf("kind %s: owner Write = %v", k, err)
		}
		eventually(t, "input to reach the process", func() bool { return string(fp.Input()) == "x" })
		listed, ok := e.info("alice", info.ID)
		if !ok || (k == terminal.KindLogin && listed.ProjectID != "") {
			t.Errorf("kind %s: List = %+v (found %v)", k, listed, ok)
		}
	}
}

// TestF09_B_accessOthersAgentTerminalsReadOnly: TERMINAL-ACCESS: another member and a
// viewer attach an agent terminal read-only; their input never reaches the process.
func TestF09_B_accessOthersAgentTerminalsReadOnly(t *testing.T) {
	e := newEnv(t)
	info, fp := e.open("alice", asKind(terminal.KindAgent))
	if err := fp.Output([]byte("agent screen\n")); err != nil {
		t.Fatal(err)
	}
	e.waitReplay("alice", info.ID, "agent output", func(b []byte) bool { return string(b) == "agent screen\n" })
	for _, who := range []string{"bob", "vera"} {
		a, err := e.tryAttach(who, info.ID, 100, 30, true)
		if err != nil {
			t.Fatalf("%s attach to an agent terminal of another member: %v", who, err)
		}
		if !a.ReadOnly || string(a.Replay) != "agent screen\n" {
			t.Errorf("%s: ReadOnly %v, replay %q; want read-only with the scrollback", who, a.ReadOnly, a.Replay)
		}
		if err := a.Write([]byte("rm -rf\n")); !errors.Is(err, terminal.ErrPermissionDenied) {
			t.Errorf("%s: Write = %v, want permission_denied", who, err)
		}
		a.Resize(120, 40)
		if !contains(ids(e.list(who, "")), info.ID) {
			t.Errorf("%s: the agent terminal is not listed", who)
		}
	}
	if len(fp.Input()) != 0 {
		t.Errorf("input %q from read-only attachments reached the process", fp.Input())
	}
	if n := len(fp.Sizes()); n != 1 {
		t.Errorf("a read-only attachment resized the process (%v)", fp.Sizes())
	}
}

func contains(m map[string]bool, id string) bool { return m[id] }

// TestF09_B_accessOthersShellAndLoginDenied: TERMINAL-ACCESS: another member's shell and
// login terminals are denied (attach) and not listed; a viewer gets no shell either.
func TestF09_B_accessOthersShellAndLoginDenied(t *testing.T) {
	e := newEnv(t)
	shell, _ := e.open("alice")
	login, _ := e.open("alice", asKind(terminal.KindLogin))
	for _, who := range []string{"bob", "vera"} {
		for _, tid := range []string{shell.ID, login.ID} {
			if _, err := e.tryAttach(who, tid, 80, 24, true); !errors.Is(err, terminal.ErrPermissionDenied) {
				t.Errorf("%s attach to alice's terminal %s: %v, want permission_denied", who, tid, err)
			}
		}
		l := ids(e.list(who, ""))
		if l[shell.ID] || l[login.ID] {
			t.Errorf("%s sees alice's shell or login terminal in List", who)
		}
	}
	if l := ids(e.list("alice", "")); !l[shell.ID] || !l[login.ID] {
		t.Errorf("alice's own List misses her terminals: %v", l)
	}
	if l := ids(e.list("alice", e.project)); !l[shell.ID] || l[login.ID] {
		t.Errorf("List filtered by project: %v, want the shell terminal and not the project-less login terminal", l)
	}
}

// TestF09_B_accessNeedsProjectAccess: a member without access to the project does not see
// or attach its terminals, agent terminals included.
func TestF09_B_accessNeedsProjectAccess(t *testing.T) {
	e := newEnv(t)
	info, _ := e.open("alice", asKind(terminal.KindAgent))
	if _, err := e.tryAttach("carol", info.ID, 80, 24, true); !errors.Is(err, terminal.ErrPermissionDenied) && !errors.Is(err, terminal.ErrNotFound) {
		t.Errorf("carol attach = %v, want permission_denied", err)
	}
	if ids(e.list("carol", ""))[info.ID] {
		t.Error("carol sees a terminal of a project she cannot access")
	}
}

// TestF09_B_accessCloseOwnOrAdmin: Owner and Admin may close any terminal; a member only
// their own.
func TestF09_B_accessCloseOwnOrAdmin(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	shell, fp := e.open("alice")
	agent, fpAgent := e.open("alice", asKind(terminal.KindAgent))
	login, fpLogin := e.open("alice", asKind(terminal.KindLogin))
	for _, who := range []string{"bob", "vera", "carol"} {
		for _, tid := range []string{shell.ID, agent.ID, login.ID} {
			if err := e.m.Close(ctx, e.caller(who), tid); !errors.Is(err, terminal.ErrPermissionDenied) {
				t.Errorf("%s Close of alice's terminal = %v, want permission_denied", who, err)
			}
		}
	}
	if fp.Exited() || fpAgent.Exited() || fpLogin.Exited() {
		t.Fatal("a denied Close ended a process")
	}
	if err := e.m.Close(ctx, e.caller("admin"), shell.ID); err != nil {
		t.Errorf("admin Close of a member's shell: %v", err)
	}
	if err := e.m.Close(ctx, e.caller("owner"), login.ID); err != nil {
		t.Errorf("owner Close of a member's login terminal: %v", err)
	}
	if err := e.m.Close(ctx, e.caller("alice"), agent.ID); err != nil {
		t.Errorf("alice Close of her own terminal: %v", err)
	}
	if !fp.Exited() || !fpAgent.Exited() || !fpLogin.Exited() {
		t.Error("an allowed Close left a process running")
	}
}
