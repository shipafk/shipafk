package project_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/project"
)

func (e *env) restore(who, projectID string) proj {
	e.t.Helper()
	return e.projectOf(e.ok(who, "project.restore", map[string]any{"project_id": projectID}))
}

// refused calls project.create or project.restore, which must fail at the limit with the
// sentence want and leave no folder and no row.
func (e *env) refused(method string, params map[string]any, want string) {
	e.t.Helper()
	before, rows := entries(e.t, e.root), e.rowCount()
	err := e.fail("owner", method, params, "resource_exhausted")
	if err.Message != want {
		e.t.Errorf("%s %v says %q, want %q", method, params, err.Message, want)
	}
	if after := entries(e.t, e.root); !slices.Equal(before, after) {
		e.t.Errorf("%s %v left a folder: %v, want %v", method, params, after, before)
	}
	if n := e.rowCount(); n != rows {
		e.t.Errorf("%s %v left %d rows, want %d", method, params, n, rows)
	}
}

const oneOfOne = "Your plan allows 1 active project, and 1 is in use. Archive one to free a place."

func TestF10_A6_everyWayToAddAProjectIsRefusedAtTheLimit(t *testing.T) {
	c := newCloneEnv(t)
	c.srv.bare(t, "widget", "main", map[string][]byte{"README.md": []byte("widget\n")}, "")
	repo := makeRepo(t, filepath.Join(c.outside, "adopted"))
	old := c.createEmpty("owner", "old")
	c.archive("owner", old.ID)
	first := c.createEmpty("owner", "first")
	c.limit.Store(1)

	clone := map[string]any{"source": "url", "url": c.srv.url("widget")}
	adopt := map[string]any{"source": "adopt", "path": repo}
	tree := snapshot(t, repo)
	c.refused("project.create", map[string]any{"source": "empty", "name": "second"}, oneOfOne)
	c.refused("project.create", adopt, oneOfOne)
	c.refused("project.create", clone, oneOfOne)
	c.refused("project.restore", map[string]any{"project_id": old.ID}, oneOfOne)
	sameSnapshot(t, "a refused adopt", tree, snapshot(t, repo))
	if n := c.srv.hits.Load(); n != 0 {
		t.Errorf("a refused clone asked the remote %d times", n)
	}
	if got := c.list("owner")[old.ID]; got.ArchivedAt == nil {
		t.Error("a refused restore brought the project back")
	}

	// After one is archived, each of them succeeds.
	c.archive("owner", first.ID)
	c.archive("owner", c.createEmpty("owner", "second").ID)
	c.archive("owner", c.adopt("owner", repo).ID)
	cloned, job := c.start("owner", clone)
	// The clone that is under way takes the place already.
	c.refused("project.restore", map[string]any{"project_id": old.ID}, oneOfOne)
	c.n.final(t, job)
	c.archive("owner", cloned.ID)
	if got := c.restore("owner", old.ID); got.ArchivedAt != nil {
		t.Errorf("archived_at = %v after a restore", *got.ArchivedAt)
	}
}

func TestF10_A5_anArchivedProjectComesBack(t *testing.T) {
	e := newEnv(t)
	p := e.createEmpty("owner", "shop")
	dir := filepath.Join(canon(t, e.root), p.Slug)
	mustWrite(t, filepath.Join(dir, "work.txt"), "mine\n", 0o644)
	e.ok("owner", "project.update", map[string]any{"project_id": p.ID, "landing": "pr"})
	before := e.list("owner")[p.ID]
	e.archive("owner", p.ID)
	tree := snapshot(t, dir)

	for _, who := range []string{"alice", "vera"} {
		e.fail(who, "project.restore", map[string]any{"project_id": p.ID}, "permission_denied")
	}
	got := e.restore("admin", p.ID)
	if !sameProject(got, before) {
		t.Errorf("the restored project is %+v, want %+v", got, before)
	}
	if listed := e.list("owner")[p.ID]; !sameProject(listed, before) {
		t.Errorf("the list has %+v, want %+v", listed, before)
	}
	sameSnapshot(t, "a restore", tree, snapshot(t, dir))
	// It is a project like any other again.
	e.ok("owner", "project.update", map[string]any{"project_id": p.ID, "landing": "queue"})

	e.fail("owner", "project.restore", map[string]any{"project_id": p.ID}, "failed_precondition")
	// An id that is no project is answered as one without access, by the router.
	e.fail("owner", "project.restore", map[string]any{"project_id": e.ids.ULID()}, "permission_denied")
}

func TestF10_A5_withoutItsRepositoryAProjectStaysArchived(t *testing.T) {
	cases := map[string]func(t *testing.T, e *env, dir string){
		"the folder is gone": func(t *testing.T, _ *env, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		},
		"no repository any more": func(t *testing.T, _ *env, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
				t.Fatal(err)
			}
		},
		"now inside another repository": func(t *testing.T, e *env, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
				t.Fatal(err)
			}
			mustGit(t, e.root, "init", "-q")
		},
	}
	if runtime.GOOS != "windows" { // a link needs a privilege there
		cases["a link to another repository"] = func(t *testing.T, e *env, dir string) {
			other := makeRepo(t, filepath.Join(e.outside, "other"))
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, dir); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			p := e.createEmpty("owner", "shop")
			e.archive("owner", p.ID)
			spoil(t, e, filepath.Join(canon(t, e.root), p.Slug))
			err := e.fail("owner", "project.restore", map[string]any{"project_id": p.ID}, "failed_precondition")
			if !strings.Contains(err.Message, "stays archived") || strings.Contains(err.Message, e.base) {
				t.Errorf("message %q", err.Message)
			}
			if got := e.list("owner")[p.ID]; got.ArchivedAt == nil {
				t.Error("the project is active")
			}
		})
	}
}

func TestF10_A7_projectsOverTheLimitKeepWorking(t *testing.T) {
	e := newEnv(t)
	var all []proj
	for _, name := range []string{"one", "two", "three"} {
		all = append(all, e.createEmpty("owner", name))
	}
	e.limit.Store(1)
	for _, p := range all {
		e.ok("owner", "project.get", map[string]any{"project_id": p.ID})
		e.ok("owner", "project.update", map[string]any{"project_id": p.ID, "landing": "pr"})
		if got := e.list("owner")[p.ID]; got.ArchivedAt != nil {
			t.Errorf("%s is archived", p.Slug)
		}
	}
	fourth := map[string]any{"source": "empty", "name": "four"}
	e.refused("project.create", fourth, "Your plan allows 1 active project, and 3 are in use. Archive 3 to free a place.")

	// A larger plan counts at once.
	e.limit.Store(3)
	e.refused("project.create", fourth, "Your plan allows 3 active projects, and 3 are in use. Archive one to free a place.")
	e.limit.Store(4)
	e.ok("owner", "project.create", fourth)
}

func TestF10_A6_twoCallsCannotTakeTheLastPlace(t *testing.T) {
	e := newEnv(t)
	old := e.createEmpty("owner", "old")
	e.archive("owner", old.ID)
	e.limit.Store(2)
	e.createEmpty("owner", "first")

	requests := []string{fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"project.restore","params":{"project_id":%q}}`, old.ID)}
	for i := range 5 {
		requests = append(requests, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"project.create","params":{"source":"empty","name":"n%d"}}`, i))
	}
	codes := make([]string, len(requests))
	var wg sync.WaitGroup
	for i, request := range requests {
		wg.Go(func() {
			var a answer
			if err := json.Unmarshal(e.router.Serve(context.Background(), e.who["owner"], []byte(request)), &a); err != nil {
				codes[i] = err.Error()
			} else if a.Error != nil {
				codes[i] = a.Error.Data.Code
			}
		})
	}
	wg.Wait()
	won := 0
	for i, code := range codes {
		switch code {
		case "":
			won++
		case "resource_exhausted":
		default:
			t.Errorf("request %d answered %q", i, code)
		}
	}
	if active, _, _, err := e.svc.Usage(context.Background()); won != 1 || err != nil || active != 2 {
		t.Errorf("%d calls succeeded and %d projects are active (%v), want 1 and 2", won, active, err)
	}
}

func TestF10_A6_withoutAKnownLimitNothingIsRefused(t *testing.T) {
	for name, mod := range map[string]func(*project.Config){
		"not known yet":         func(*project.Config) {},
		"a server of one's own": func(c *project.Config) { c.Limit = nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, mod)
			for i := range 4 {
				e.archive("owner", e.createEmpty("owner", fmt.Sprintf("a%d", i)).ID)
				e.createEmpty("owner", fmt.Sprintf("b%d", i))
			}
			for id, p := range e.list("owner") {
				if p.ArchivedAt != nil {
					e.restore("owner", id)
				}
			}
			if _, _, limited, err := e.svc.Usage(context.Background()); limited || err != nil {
				t.Errorf("limited = %v, %v", limited, err)
			}
		})
	}
}
