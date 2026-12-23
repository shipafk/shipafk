package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

type historyNotifier struct{}

func (historyNotifier) Notify(context.Context, string, any, rpc.Audience) {}

// historyRig is a service whose one project is a fresh repository on the branch main.
type historyRig struct {
	t    *testing.T
	svc  *Service
	dir  string
	tick int // gives every commit its own second, so the log order is fixed
}

func newHistoryRig(t *testing.T) *historyRig {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: historyNotifier{}, IDs: ids})
	t.Cleanup(func() { stop(); jobs.Wait() })

	rig := &historyRig{t: t, dir: t.TempDir()}
	rig.svc, err = New(Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: historyNotifier{},
		Project: func(context.Context, string) (string, error) { return rig.dir, nil },
		Env:     func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rig.git("init", "-b", "main")
	return rig
}

// git runs git in the repository without the configuration of the machine.
func (r *historyRig) git(args ...string) string {
	r.t.Helper()
	r.tick++
	date := strconv.Itoa(1700000000+r.tick) + " +0000"
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Ravi", "GIT_AUTHOR_EMAIL=ravi@example.com", "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=Ravi", "GIT_COMMITTER_EMAIL=ravi@example.com", "GIT_COMMITTER_DATE="+date)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *historyRig) commit(subject string) {
	r.t.Helper()
	r.git("commit", "--allow-empty", "--allow-empty-message", "-m", subject)
}

func (r *historyRig) log(limit int) ([]logCommit, error) {
	r.t.Helper()
	params, err := json.Marshal(map[string]any{"project_id": "project-1", "root": "main", "limit": limit})
	if err != nil {
		r.t.Fatal(err)
	}
	res, err := r.svc.history(context.Background(), &rpc.Request{Method: "git.log", Params: params})
	if err != nil {
		return nil, err
	}
	return res.(logResult).Commits, nil
}

func TestF18_logParsesQuotesEmptySubjectsAndMerges(t *testing.T) {
	rig := newHistoryRig(t)
	quoted := "'single' \"double\" `back` ‘curly’ “double curly” «angled» \\ done"
	rig.commit(quoted)
	rig.commit("")
	rig.git("switch", "-c", "side")
	rig.commit("on the side")
	rig.git("switch", "main")
	rig.git("merge", "--no-ff", "-m", "Merge branch 'side'", "side")

	commits, err := rig.log(200)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Merge branch 'side'", "on the side", "", quoted}
	if len(commits) != len(want) {
		t.Fatalf("got %d commits, want %d", len(commits), len(want))
	}
	for i, c := range commits {
		if c.Subject != want[i] || c.Author != "Ravi" || len(c.SHA) != 40 || c.TS < 1700000000000 {
			t.Errorf("commit %d: got %+v, want subject %q", i, c, want[i])
		}
	}
	if head := rig.git("rev-parse", "HEAD"); commits[0].SHA != head {
		t.Errorf("first commit is %s, want HEAD %s", commits[0].SHA, head)
	}

	limited, err := rig.log(1)
	if err != nil || len(limited) != 1 {
		t.Errorf("limit 1: got %d commits and error %v", len(limited), err)
	}
}

func TestF18_logOfARepositoryWithoutCommitsIsEmpty(t *testing.T) {
	commits, err := newHistoryRig(t).log(50)
	if err != nil {
		t.Fatal(err)
	}
	if commits == nil || len(commits) != 0 {
		t.Errorf("got %#v, want an empty list", commits)
	}
}

func TestF18_logRefusesALimitOutsideItsRange(t *testing.T) {
	rig := newHistoryRig(t)
	for _, limit := range []int{-1, 0, 201} {
		_, err := rig.log(limit)
		var e *rpc.Error
		if !errors.As(err, &e) || e.DataCode != "invalid_argument" {
			t.Errorf("limit %d: got %v, want invalid_argument", limit, err)
		}
	}
}

// call runs one of the branch handlers for the project.
func (r *historyRig) call(h rpc.Handler, name string) ([]branchInfo, error) {
	r.t.Helper()
	params, err := json.Marshal(map[string]any{"project_id": "project-1", "name": name})
	if err != nil {
		r.t.Fatal(err)
	}
	res, err := h(context.Background(), &rpc.Request{Params: params})
	if err != nil {
		return nil, err
	}
	return res.(branchesResult).Branches, nil
}

func (r *historyRig) list() []branchInfo {
	r.t.Helper()
	list, err := r.call(r.svc.branches, "")
	if err != nil {
		r.t.Fatal(err)
	}
	return list
}

// remoteOnly gives the repository a remote with the head branch and no local one. Nothing
// is fetched: the remote-tracking ref is written directly.
func (r *historyRig) remoteOnly(remote, branch string) {
	r.t.Helper()
	if !strings.Contains("\n"+r.git("remote")+"\n", "\n"+remote+"\n") {
		r.git("remote", "add", remote, "https://example.invalid/"+remote+".git")
	}
	r.git("update-ref", "refs/remotes/"+remote+"/"+branch, "HEAD")
}

func (r *historyRig) head() string {
	r.t.Helper()
	return r.git("symbolic-ref", "HEAD")
}

func historyWantCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) || e.DataCode != code {
		t.Errorf("%s: got %v, want %s", what, err, code)
	}
}

func historyFind(list []branchInfo, name string) (branchInfo, bool) {
	for _, b := range list {
		if b.Name == name {
			return b, true
		}
	}
	return branchInfo{}, false
}

func TestF18_branchesListsLocalHeadsOnly(t *testing.T) {
	rig := newHistoryRig(t)
	if list := rig.list(); list == nil || len(list) != 0 {
		t.Errorf("without commits: got %#v, want an empty list", list)
	}
	rig.commit("first")
	rig.remoteOnly("origin", "far")
	rig.git("branch", "--track", "near", "refs/remotes/origin/far")
	// A tag with the name of a branch makes the short form of the ref ambiguous.
	rig.git("tag", "near")

	list := rig.list()
	if len(list) != 2 {
		t.Fatalf("got %+v, want main and near", list)
	}
	if b, ok := historyFind(list, "main"); !ok || !b.Current || b.Upstream != nil {
		t.Errorf("main: got %+v", b)
	}
	if b, ok := historyFind(list, "near"); !ok || b.Current || b.Upstream == nil || *b.Upstream != "origin/far" {
		t.Errorf("near: got %+v", b)
	}
	for _, name := range []string{"far", "origin/far"} {
		if _, ok := historyFind(list, name); ok {
			t.Errorf("the remote-only branch is listed as %s", name)
		}
	}

	rig.git("switch", "--detach")
	for _, b := range rig.list() {
		if b.Current {
			t.Errorf("detached HEAD: %s is marked current", b.Name)
		}
	}
}

func TestF18_createMakesABranchWithoutSwitching(t *testing.T) {
	rig := newHistoryRig(t)
	rig.commit("first")
	list, err := rig.call(rig.svc.branchCreate, "feature/new")
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := historyFind(list, "feature/new"); !ok || b.Current || b.Upstream != nil {
		t.Errorf("got %+v in %+v", b, list)
	}
	if head := rig.head(); head != "refs/heads/main" {
		t.Errorf("HEAD moved to %s", head)
	}
	if got, want := rig.git("rev-parse", "refs/heads/feature/new"), rig.git("rev-parse", "HEAD"); got != want {
		t.Errorf("the branch is at %s, want %s", got, want)
	}
}

func TestF18_createRefusesBadTakenAndReservedNames(t *testing.T) {
	rig := newHistoryRig(t)
	rig.commit("first")
	rig.git("branch", "taken/one")
	before := len(rig.list())
	for _, c := range []struct{ name, code string }{
		{"-x", "invalid_argument"},
		{"a..b", "invalid_argument"},
		{"a b", "invalid_argument"},
		{"@{-1}", "invalid_argument"},
		{"", "invalid_argument"},
		{"main", "conflict"},
		{"taken/one", "conflict"},
		{"taken", "conflict"},
		{brand.BranchPrefix + "mine", "invalid_argument"},
	} {
		_, err := rig.call(rig.svc.branchCreate, c.name)
		historyWantCode(t, strconv.Quote(c.name), err, c.code)
	}
	if after := len(rig.list()); after != before {
		t.Errorf("there are %d branches, want %d", after, before)
	}
}

func TestF18_createBeforeTheFirstCommitIsRefused(t *testing.T) {
	rig := newHistoryRig(t)
	_, err := rig.call(rig.svc.branchCreate, "early")
	historyWantCode(t, "no commits", err, "failed_precondition")
}

func TestF18_checkoutSwitchesToALocalBranch(t *testing.T) {
	rig := newHistoryRig(t)
	rig.commit("first")
	rig.git("branch", "other")
	list, err := rig.call(rig.svc.checkout, "other")
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := historyFind(list, "other"); !ok || !b.Current {
		t.Errorf("got %+v", list)
	}
	if head := rig.head(); head != "refs/heads/other" {
		t.Errorf("HEAD is %s", head)
	}
}

func TestF18_checkoutOfADirtyCheckoutIsRefused(t *testing.T) {
	rig := newHistoryRig(t)
	rig.commit("first")
	rig.git("branch", "other")
	if err := os.WriteFile(filepath.Join(rig.dir, "untracked"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := rig.call(rig.svc.checkout, "other")
	historyWantCode(t, "dirty checkout", err, "main_checkout_dirty")
	if head := rig.head(); head != "refs/heads/main" {
		t.Errorf("HEAD moved to %s", head)
	}
}

func TestF18_checkoutOfABranchUsedByAWorktreeIsRefused(t *testing.T) {
	rig := newHistoryRig(t)
	rig.commit("first")
	name := brand.BranchPrefix + "session-0a1b"
	rig.git("worktree", "add", "-b", name, filepath.Join(t.TempDir(), "tree"))
	_, err := rig.call(rig.svc.checkout, name)
	historyWantCode(t, "branch of a worktree", err, "failed_precondition")
	if head := rig.head(); head != "refs/heads/main" {
		t.Errorf("HEAD moved to %s", head)
	}
}

func TestF18_checkoutOfARemoteBranchCreatesATrackingBranch(t *testing.T) {
	for _, name := range []string{"origin/x", "x"} {
		t.Run(strings.ReplaceAll(name, "/", "-"), func(t *testing.T) {
			rig := newHistoryRig(t)
			rig.commit("first")
			rig.remoteOnly("origin", "x")
			rig.git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/x")
			if _, ok := historyFind(rig.list(), "x"); ok {
				t.Fatal("the remote-only branch is listed before checkout")
			}
			list, err := rig.call(rig.svc.checkout, name)
			if err != nil {
				t.Fatal(err)
			}
			b, ok := historyFind(list, "x")
			if !ok || !b.Current || b.Upstream == nil || *b.Upstream != "origin/x" {
				t.Errorf("got %+v in %+v", b, list)
			}
			if head := rig.head(); head != "refs/heads/x" {
				t.Errorf("HEAD is %s", head)
			}
		})
	}
}

func TestF18_checkoutRefusesRemoteNamesItCannotResolve(t *testing.T) {
	rig := newHistoryRig(t)
	rig.commit("first")
	rig.remoteOnly("origin", "x")
	rig.git("branch", "x")
	rig.commit("second")
	rig.remoteOnly("origin", "both")
	rig.remoteOnly("fork", "both")
	rig.remoteOnly("origin", brand.BranchPrefix+"theirs")
	rig.git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/both")
	old := rig.git("rev-parse", "refs/heads/x")

	for _, c := range []struct{ name, code string }{
		{"origin/x", "conflict"},
		{"both", "conflict"},
		{brand.BranchPrefix + "theirs", "invalid_argument"},
		{"origin/" + brand.BranchPrefix + "theirs", "invalid_argument"},
		{"origin/HEAD", "not_found"},
		{"HEAD", "not_found"},
		{"refs/heads/x", "not_found"},
		{"main~1", "not_found"},
		{"nowhere", "not_found"},
		{"--detach", "not_found"},
	} {
		_, err := rig.call(rig.svc.checkout, c.name)
		historyWantCode(t, c.name, err, c.code)
	}
	if head := rig.head(); head != "refs/heads/main" {
		t.Errorf("HEAD moved to %s", head)
	}
	if now := rig.git("rev-parse", "refs/heads/x"); now != old {
		t.Errorf("x moved from %s to %s", old, now)
	}
	if list := rig.list(); len(list) != 2 {
		t.Errorf("got %+v, want only main and x", list)
	}
}

func TestF18_parseLogLeavesOutARecordThatWasCut(t *testing.T) {
	out := "aaa\x1f1\x1fRavi\x1fwith \x1f inside\x00bbb\x1f2\x1fRavi\x1fcu"
	got := parseLog(out, true)
	if len(got) != 1 || got[0].Subject != "with \x1f inside" || got[0].TS != 1000 {
		t.Errorf("got %+v, want only the complete record", got)
	}
}
