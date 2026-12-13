package fs_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	ofs "github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/rpc"
)

const day = 24 * time.Hour

// trashOf lists the entries of <data>/trash/<project>; none when it does not exist.
func trashOf(t *testing.T, x *wenv, project string) []string {
	t.Helper()
	des, err := os.ReadDir(filepath.Join(x.data, "trash", project))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range des {
		out = append(out, d.Name())
	}
	return out
}

func trashed(ms int64, name string) string { return strconv.FormatInt(ms, 10) + "-" + name }

func gone(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	return errors.Is(err, fs.ErrNotExist)
}

// eventually polls cond for up to 5 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// fs.delete moves the entry to <data>/trash/<project_id>/<unix_ms>-<name>, the time from
// the injected clock, for files and folders, in the main checkout and in a session root.
func TestF11_B_deleteMovesToTrashUnderProjectWithUnixMsName(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, "a.txt"), "A\n")
	write(t, filepath.Join(x.main, "dir", "deep", "x.txt"), "X\n")
	write(t, filepath.Join(x.main, "sub", "b.txt"), "B\n")
	write(t, filepath.Join(x.sess, "s.txt"), "S\n")
	ms := t1.UnixMilli()
	tr := filepath.Join(x.data, "trash", projA)

	for _, p := range []string{"a.txt", "dir"} {
		if raw := x.ok("alice", "fs.delete", pp(p)); string(raw) != "{}" {
			t.Errorf("fs.delete result %s, want {}", raw)
		}
	}
	x.clk.Advance(time.Millisecond)
	x.ok("alice", "fs.delete", pp("sub/b.txt"))
	x.ok("alice", "fs.delete", map[string]any{"project_id": projA, "root": sessA, "path": "s.txt"})
	x.fail("alice", "fs.delete", pp("missing.txt"), "not_found")

	for _, p := range []string{"a.txt", "dir", filepath.Join("sub", "b.txt")} {
		if !gone(t, filepath.Join(x.main, p)) {
			t.Errorf("a deleted entry is still in the root")
		}
	}
	if !gone(t, filepath.Join(x.sess, "s.txt")) {
		t.Errorf("a deleted entry is still in the session root")
	}
	fileIs(t, filepath.Join(tr, trashed(ms, "a.txt")), "A\n")
	fileIs(t, filepath.Join(tr, trashed(ms, "dir"), "deep", "x.txt"), "X\n")
	fileIs(t, filepath.Join(tr, trashed(ms+1, "b.txt")), "B\n")
	fileIs(t, filepath.Join(tr, trashed(ms+1, "s.txt")), "S\n")
	want := []string{trashed(ms, "a.txt"), trashed(ms, "dir"), trashed(ms+1, "b.txt"), trashed(ms+1, "s.txt")}
	if got := trashOf(t, x, projA); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("trash holds %q, want %q", got, want)
	}
	if got := trashOf(t, x, projB); len(got) != 0 {
		t.Errorf("another project's trash holds %q", got)
	}
}

// Two deletes of the same name in one millisecond both stay in the trash.
func TestF11_B_trashNameCollisionKeepsBoth(t *testing.T) {
	x := newWenv(t)
	a := filepath.Join(x.main, "a.txt")
	write(t, a, "first\n")
	x.ok("alice", "fs.delete", pp("a.txt"))
	write(t, a, "second\n")
	x.ok("alice", "fs.delete", pp("a.txt"))

	ms := t1.UnixMilli()
	got := trashOf(t, x, projA)
	if len(got) != 2 || !slices.Contains(got, trashed(ms, "a.txt")) {
		t.Fatalf("trash holds %q, want %s and a second entry", got, trashed(ms, "a.txt"))
	}
	lead := regexp.MustCompile(`^([0-9]+)-.+$`)
	var contents []string
	for _, n := range got {
		m := lead.FindStringSubmatch(n)
		if m == nil {
			t.Fatalf("trash entry %q is not <unix_ms>-<name>", n)
		}
		if v, _ := strconv.ParseInt(m[1], 10, 64); v < ms || v > ms+1000 {
			t.Errorf("trash entry %q is not named for the delete time", n)
		}
		b, err := os.ReadFile(filepath.Join(x.data, "trash", projA, n))
		if err != nil {
			t.Fatal(err)
		}
		contents = append(contents, string(b))
	}
	slices.Sort(contents)
	if !slices.Equal(contents, []string{"first\n", "second\n"}) {
		t.Errorf("the trash lost one of the two deleted files")
	}
}

// MINOR: deleting the root or .git is refused and nothing moves.
func TestF11_A5_deleteRootOrDotGitRefused(t *testing.T) {
	x := newWenv(t)
	write(t, filepath.Join(x.main, ".git", "HEAD"), "ref: refs/heads/main\n")
	write(t, filepath.Join(x.main, ".git", "config"), "[core]\n")
	write(t, filepath.Join(x.main, "in.txt"), "inside\n")
	write(t, filepath.Join(x.sess, ".git"), "gitdir: elsewhere\n") // a worktree's .git file
	paths := []string{"", ".", "./", ".git", ".git/", "./.git", "sub/../.git", "in.txt/.."}
	a, errA := os.Stat(filepath.Join(x.main, ".git"))
	b, errB := os.Stat(filepath.Join(x.main, ".GIT"))
	if errA == nil && errB == nil && os.SameFile(a, b) {
		paths = append(paths, ".GIT", ".Git/") // the same folder on a case-insensitive volume
	}
	before := snapshot(t, x.base)
	for _, p := range paths {
		refused(t, x.call("alice", "fs.delete", pp(p)), "fs.delete "+strconv.Quote(p))
	}
	for _, p := range []string{".", ".git"} {
		refused(t, x.call("alice", "fs.delete", map[string]any{"project_id": projA, "root": sessA, "path": p}), "fs.delete in the session root "+p)
	}
	sameTree(t, "refused deletes", before, snapshot(t, x.base))
	if got := trashOf(t, x, projA); len(got) != 0 {
		t.Errorf("trash holds %q after refused deletes", got)
	}
}

// The purge removes trash entries older than 7 days by their <unix_ms> name on the time
// it is given: 7 days minus 1 ms is kept, 7 days plus 1 ms is gone. There is no restore
// method.
func TestF11_A5_trashPurgeAfter7DaysOnInjectedClock(t *testing.T) {
	x := newWenv(t)
	ms := t1.UnixMilli()
	tr := filepath.Join(x.data, "trash")
	write(t, filepath.Join(tr, projA, trashed(ms, "a.txt")), "a\n")
	write(t, filepath.Join(tr, projB, trashed(ms, "dir"), "deep", "x.txt"), "x\n")
	write(t, filepath.Join(tr, projA, trashed(ms+2, "b.txt")), "b\n")
	write(t, filepath.Join(x.data, "inner", trashed(ms, "keep.txt")), "not trash\n")
	write(t, filepath.Join(x.main, "c.txt"), "c\n")
	x.ok("alice", "fs.delete", pp("c.txt")) // trashed at t1 on the injected clock

	if err := ofs.PurgeTrash(x.data, t1.Add(7*day-time.Millisecond)); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}
	for _, p := range []string{
		filepath.Join(projA, trashed(ms, "a.txt")), filepath.Join(projB, trashed(ms, "dir")),
		filepath.Join(projA, trashed(ms+2, "b.txt")), filepath.Join(projA, trashed(ms, "c.txt")),
	} {
		if gone(t, filepath.Join(tr, p)) {
			t.Errorf("an entry 7 days minus 1 ms old was purged")
		}
	}

	if err := ofs.PurgeTrash(x.data, t1.Add(7*day+time.Millisecond)); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}
	for _, p := range []string{filepath.Join(projA, trashed(ms, "a.txt")), filepath.Join(projB, trashed(ms, "dir")), filepath.Join(projA, trashed(ms, "c.txt"))} {
		if !gone(t, filepath.Join(tr, p)) {
			t.Errorf("an entry 7 days plus 1 ms old was kept")
		}
	}
	if gone(t, filepath.Join(tr, projA, trashed(ms+2, "b.txt"))) {
		t.Errorf("an entry 7 days minus 1 ms old was purged")
	}
	fileIs(t, filepath.Join(x.data, "inner", trashed(ms, "keep.txt")), "not trash\n")

	if err := ofs.PurgeTrash(x.data, t1.Add(7*day+3*time.Millisecond)); err != nil {
		t.Fatalf("PurgeTrash: %v", err)
	}
	if !gone(t, filepath.Join(tr, projA, trashed(ms+2, "b.txt"))) {
		t.Errorf("an entry 7 days plus 1 ms old was kept")
	}
	// A data directory without a trash is fine.
	if err := ofs.PurgeTrash(t.TempDir(), t1); err != nil {
		t.Errorf("PurgeTrash without a trash folder: %v", err)
	}

	// Only the file methods count: env.restore is the F-22 environment-history method (SPEC 6.2),
	// not a trash restore.
	for _, n := range rpc.Names() {
		if !strings.HasPrefix(n, "fs.") {
			continue
		}
		if l := strings.ToLower(n); strings.Contains(l, "restore") || strings.Contains(l, "trash") || strings.Contains(l, "undelete") {
			t.Errorf("method %s restores from the trash; MINOR has no restore method", n)
		}
	}
}

// The writer purges once at start, before StartPurge returns, then daily on the injected
// clock, and stops when its context ends.
func TestF11_B_trashPurgeAtStartAndDailyOnInjectedClock(t *testing.T) {
	x := newWenv(t)
	ms := t1.UnixMilli()
	tr := filepath.Join(x.data, "trash")
	old := filepath.Join(tr, projA, trashed(ms-7*day.Milliseconds()-1, "old.txt"))
	fresh := filepath.Join(tr, projA, trashed(ms+time.Hour.Milliseconds(), "fresh.txt"))
	write(t, old, "old\n")
	write(t, fresh, "fresh\n")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := x.wr.StartPurge(ctx); err != nil {
		t.Fatalf("StartPurge: %v", err)
	}
	if !gone(t, old) {
		t.Fatalf("the purge at start kept an entry more than 7 days old")
	}
	if gone(t, fresh) {
		t.Fatalf("the purge at start removed a fresh entry")
	}

	tick := func() {
		eventually(t, "the daily purge timer is armed", func() bool { return x.clk.Pending() >= 1 })
		x.clk.Advance(day)
	}
	for range 6 {
		tick()
	}
	// Projects are purged in name order, so the sentinel in projZ goes after projA's pass.
	sentinel := filepath.Join(tr, projZ, trashed(ms-1, "sentinel.txt"))
	write(t, sentinel, "s\n")
	tick() // t1 + 7 days: the sentinel is 7 days plus 1 ms old, fresh 7 days minus 1 h
	eventually(t, "the 7th daily purge removes the sentinel", func() bool { return gone(t, sentinel) })
	if gone(t, fresh) {
		t.Fatalf("the daily purge removed an entry younger than 7 days")
	}
	tick() // t1 + 8 days: fresh is older than 7 days
	eventually(t, "the 8th daily purge removes the entry", func() bool { return gone(t, fresh) })

	cancel()
	eventually(t, "the purge timer stops with its context", func() bool { return x.clk.Pending() == 0 })
}
