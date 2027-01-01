package daemon_test

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
)

// S66a (F-27 has no numbered AC here; the rule is SPEC 4.6 / PROTOCOL 6.2: every method of
// the generated permission table is either served by a registered handler or deferred to
// a named milestone). The table below is written by hand on purpose: a new schema method,
// or a handler for a method nobody listed, must fail this test until a person decides.
//
// Contract the test relies on: (*rpc.Router).HandledMethods() lists, sorted, the methods
// that have a handler (the read-only accessor S66a adds to internal/rpc).

// methodRow is one owner of a group of methods. For a handled method owner is the slice
// that registered it and deferred is empty; for a deferred one owner is the feature that
// will serve it and deferred is the milestone (SPEC 3.9 and the feature's milestone).
type methodRow struct {
	owner, deferred string
	methods         []string
}

var methodRows = []methodRow{
	// Served at M3.
	{"S27b", "", []string{"hello"}},
	{"S22", "", []string{"auth.challenge"}},
	{"S31", "", []string{"pair.complete"}},
	{"S33", "", []string{"device.invite", "device.list", "device.revoke", "member.invite", "member.list"}},
	{"S39", "", []string{"device.push.register", "notify.settings.get", "notify.settings.set"}},
	{"S34", "", []string{"server.status"}},
	{"S38b", "", []string{"server.update.start"}},
	{"S49", "", []string{"terminal.attach", "terminal.close", "terminal.list", "terminal.open", "terminal.resize"}},
	{"S55", "", []string{"project.archive", "project.create", "project.get", "project.list", "project.update"}},
	{"S58", "", []string{"github.repos.list"}},
	{"S56", "", []string{"integration.disconnect", "integration.list"}},
	{"S57", "", []string{"integration.connect.start", "integration.install"}},
	{"S59", "", []string{"fs.list", "fs.read", "fs.search"}},
	{"S61", "", []string{"fs.delete", "fs.mkdir", "fs.rename", "fs.write", "fs.write.begin"}},
	{"S63a", "", []string{"fs.upload.begin"}},
	{"S63b", "", []string{"fs.download.begin"}},
	{"S1-M14", "", []string{"agent.auth.login.start", "agent.auth.status"}},
	{"S1-M16", "", []string{"git.branch.create", "git.branches", "git.checkout", "git.commit", "git.diff", "git.discard", "git.fetch", "git.log", "git.pull", "git.push", "git.stage", "git.status", "git.unstage", "member.profile.get", "member.profile.set"}},
	{"S1-M15", "", []string{"session.end", "session.get", "session.interrupt", "session.list", "session.prompt", "session.rename", "session.resume", "session.start", "session.worktree.remove"}},
	{"S1-M17", "", []string{"approval.decide", "session.attach.begin", "session.event.blob", "session.events"}},
	{"S1-M18", "", []string{"landing.cancel", "landing.continue", "landing.enqueue", "landing.list", "landing.resolution.approve", "landing.retry"}},
	{"S1-M19", "", []string{"github.pr.create", "github.pr.get", "github.pr.list", "github.pr.merge", "github.pr.review", "github.pr.update_branch", "github.runs.get", "github.runs.list", "github.runs.rerun"}},
	{"S1-M23", "", []string{"env.files", "env.get", "env.history", "env.restore", "env.reveal", "env.set", "env.unset"}},
	{"S1-M23", "", []string{"action.cancel", "action.list", "action.run", "action.runs", "service.list", "service.restart", "service.start", "service.stop"}},
	{"S1-M24", "", []string{"integration.check", "integration.connect.submit"}},
	{"S1-M25", "", []string{"agent.config.delete", "agent.config.list", "agent.config.read", "agent.config.write"}},
	{"S1-M26", "", []string{"preview.dial", "preview.ports"}},
	{"S1-M26", "", []string{"db.connections.create", "db.connections.delete", "db.connections.list", "db.connections.test", "db.connections.update", "db.export", "db.import", "db.local.start", "db.local.status", "db.local.stop", "db.query", "db.query.cancel", "db.schema", "db.table.rows", "db.unlock"}},
	{"S1-M29", "", []string{"audit.list", "member.remove", "member.update"}},
	{"S11-M32", "", []string{"server.packages.get", "server.packages.set", "server.restart"}},
	{"S1-M36", "", []string{"agent.commands", "git.changes", "git.changes.diff", "session.configure", "session.fork", "session.review", "session.rewind"}},
	{"S1-M36", "", []string{"github.pr.files", "github.pr.thread.reply", "github.pr.thread.resolve", "github.pr.threads"}},
	{"S2-M37", "", []string{"project.restore"}},
	// No method is deferred. A new one needs a handler, or a row here with its milestone.
}

// coverageProblems compares the generated table names, the methods that have a handler
// and the hand-written rows. It returns one line per violation, none when they agree: the
// handled and the deferred sets are disjoint, their union is exactly names, no method is
// listed twice, every row is well formed.
func coverageProblems(names, handled []string, rows []methodRow) []string {
	var out []string
	deferred := map[string]string{}
	owners := map[string]string{}
	for _, r := range rows {
		if r.owner == "" {
			out = append(out, fmt.Sprintf("row %v has no owner", r.methods))
		}
		if r.deferred != "" && !slices.Contains([]string{"M4", "M5", "M6", "M7"}, r.deferred) {
			out = append(out, fmt.Sprintf("row %v: deferral %q is not one of M4 to M7", r.methods, r.deferred))
		}
		for _, m := range r.methods {
			if _, dup := owners[m]; dup {
				out = append(out, fmt.Sprintf("%s is listed twice in the table", m))
			}
			owners[m] = r.owner
			if r.deferred != "" {
				deferred[m] = r.deferred
			}
		}
	}
	for _, n := range names {
		_, listed := owners[n]
		switch {
		case !listed && slices.Contains(handled, n):
			out = append(out, fmt.Sprintf("%s has a handler but no entry in the hand-written table", n))
		case !listed:
			out = append(out, fmt.Sprintf("%s is a schema method with neither a handler nor a deferral entry", n))
		case slices.Contains(handled, n) && deferred[n] != "":
			out = append(out, fmt.Sprintf("%s has a handler but the table defers it to %s", n, deferred[n]))
		case !slices.Contains(handled, n) && deferred[n] == "":
			out = append(out, fmt.Sprintf("%s is listed as served by %s but has no handler and no deferral milestone", n, owners[n]))
		}
	}
	for m := range owners {
		if !slices.Contains(names, m) {
			out = append(out, fmt.Sprintf("%s is in the table but not in the generated permission table", m))
		}
	}
	for _, h := range handled {
		if !slices.Contains(names, h) {
			out = append(out, fmt.Sprintf("%s has a handler but is not in the generated permission table", h))
		}
	}
	slices.Sort(out)
	return out
}

var coverageSeq atomic.Int64

// startEverything starts a daemon with EVERY module daemon.Registered() lists (a temp
// data directory, a fake master key) and returns the methods that have a handler once
// every module's Init ran.
func startEverything(t *testing.T) []string {
	t.Helper()
	useMasterKey(t, newMasterKey(t))
	root := "/tmp" // macOS holds only 103 bytes of socket path
	if runtime.GOOS == "windows" {
		root = ""
	}
	home, err := os.MkdirTemp(root, "cov")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("LOCALAPPDATA", home+string(os.PathSeparator)+"AppData")
	t.Setenv("USERNAME", fmt.Sprintf("cov%d-%d", os.Getpid(), coverageSeq.Add(1)))
	l := platform.Paths(runtime.GOOS, os.Getenv, home)

	var handled []string
	probe := daemon.Module{Name: "zz-coverage-probe", Order: 1 << 29, Init: func(d *daemon.Deps) error {
		rt, ok := daemon.Lookup[*rpc.Router](d)
		if !ok {
			return fmt.Errorf("*rpc.Router is not provided by the core module")
		}
		handled = rt.HandledMethods()
		return nil
	}}
	mods := append(slices.Clone(daemon.Registered()), probe)
	stop := startDaemon(t, coreOpts(l), mods) // returns once every module started
	got := slices.Clone(handled)
	if err := stop(); err != nil {
		t.Errorf("daemon stop: %v", err)
	}
	return got
}

func TestF27_B_registeredHandlersPlusDeferredEqualGeneratedTable(t *testing.T) {
	handled := startEverything(t)
	if len(handled) == 0 {
		t.Fatal("the started daemon reports no handler (HandledMethods is not implemented, or no module registered one)")
	}
	if !slices.Contains(handled, "hello") || !slices.Contains(handled, "fs.list") {
		t.Fatalf("the handler list lacks hello or fs.list, so not every module was started: %v", handled)
	}
	if problems := coverageProblems(rpc.Names(), handled, methodRows); len(problems) != 0 {
		t.Errorf("%d of %d methods are not accounted for:\n  %s", len(problems), len(rpc.Names()), strings.Join(problems, "\n  "))
	}
	if t.Failed() {
		return
	}
	n := 0
	for _, r := range methodRows {
		if r.deferred == "" {
			n += len(r.methods)
		}
	}
	t.Logf("handled %d, deferred %d, generated table %d", n, len(rpc.Names())-n, len(rpc.Names()))
}

// The comparison itself must fail on each way the sets can drift, so the test above cannot
// pass by accident.
func TestF27_B_coverageCheckFailsWhenASetDrifts(t *testing.T) {
	rows := []methodRow{
		{"S1", "", []string{"a.one", "a.two"}},
		{"F-9", "M4", []string{"b.one"}},
	}
	names := []string{"a.one", "a.two", "b.one"}
	cases := []struct {
		name    string
		names   []string
		handled []string
		rows    []methodRow
		want    string // "" means no problem
	}{
		{"all accounted for", names, []string{"a.one", "a.two"}, rows, ""},
		{"new schema method without handler or deferral", append(slices.Clone(names), "c.new"), []string{"a.one", "a.two"}, rows, "c.new is a schema method with neither"},
		{"handler without a table entry", append(slices.Clone(names), "c.new"), []string{"a.one", "a.two", "c.new"}, rows, "c.new has a handler but no entry"},
		{"handler for a deferred method", names, []string{"a.one", "a.two", "b.one"}, rows, "b.one has a handler but the table defers it to M4"},
		{"served method lost its handler", names, []string{"a.one"}, rows, "a.two is listed as served by S1 but has no handler"},
		{"table entry for a method the schema dropped", names[:2], []string{"a.one", "a.two"}, rows, "b.one is in the table but not in the generated"},
		{"method listed twice", names, []string{"a.one", "a.two"}, append(slices.Clone(rows), methodRow{"S2", "", []string{"a.one"}}), "a.one is listed twice"},
		{"deferral to an unknown milestone", names, []string{"a.one", "a.two"}, []methodRow{rows[0], {"F-9", "M9", []string{"b.one"}}}, `deferral "M9"`},
		{"handler outside the generated table", names, []string{"a.one", "a.two", "z.ghost"}, rows, "z.ghost has a handler but is not in the generated"},
	}
	for _, c := range cases {
		got := strings.Join(coverageProblems(c.names, c.handled, c.rows), "\n")
		switch {
		case c.want == "" && got != "":
			t.Errorf("%s: unexpected problems: %s", c.name, got)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("%s: problems %q lack %q", c.name, got, c.want)
		}
	}
}

// Table hygiene without a daemon: it names every method of the generated table exactly
// once, each served row names a slice (S...) and each deferred row a feature (F-...).
func TestF27_B_tableRowsAreWellFormed(t *testing.T) {
	for _, r := range methodRows {
		switch {
		case r.deferred == "" && !strings.HasPrefix(r.owner, "S"):
			t.Errorf("handled row %v: owner %q is not a slice id", r.methods, r.owner)
		case r.deferred != "" && !strings.HasPrefix(r.owner, "F-"):
			t.Errorf("deferred row %v: owner %q is not a feature id", r.methods, r.owner)
		}
	}
	// Treating every served row as handled, the table alone must equal the generated table.
	var served []string
	for _, r := range methodRows {
		if r.deferred == "" {
			served = append(served, r.methods...)
		}
	}
	for _, p := range coverageProblems(rpc.Names(), served, methodRows) {
		t.Errorf("the table and the generated permission table disagree: %s", p)
	}
}
