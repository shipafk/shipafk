package gitops_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

const (
	resolveMember   = "member-1"
	resolveProject  = "project-1"
	resolveOther    = "project-2"
	resolveIsolated = "11111111-1111-4111-8111-111111111111"
	resolveInPlace  = "22222222-2222-4222-8222-222222222222"
	resolveEnded    = "33333333-3333-4333-8333-333333333333"
	resolveGone     = "44444444-4444-4444-8444-444444444444"
	resolveForeign  = "55555555-5555-4555-8555-555555555555"
	resolveUnknown  = "66666666-6666-4666-8666-666666666666"
)

type resolveNotifier struct{}

func (resolveNotifier) Notify(context.Context, string, any, rpc.Audience) {}

// resolveRig is a service on a fresh database with two projects and their sessions.
type resolveRig struct {
	svc                  *gitops.Service
	main, isolated, done string // folders of the first project
}

func newResolveRig(t *testing.T) resolveRig {
	t.Helper()
	base := t.TempDir()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	dir := func(name string) string {
		p := filepath.Join(base, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	rig := resolveRig{main: dir("main"), isolated: dir("isolated"), done: dir("ended")}
	other, foreign := dir("other"), dir("foreign")

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'Ravi', 'owner', 1)`, resolveMember)
	for _, p := range [][2]string{{resolveProject, rig.main}, {resolveOther, other}} {
		exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, ?, ?, ?, 'main', 1)`,
			p[0], p[0], p[0], p[1])
	}
	for _, s := range []struct {
		id, project, state, workdir string
		isolated                    int
	}{
		{resolveIsolated, resolveProject, "working", rig.isolated, 1},
		{resolveInPlace, resolveProject, "working", rig.main, 0},
		{resolveEnded, resolveProject, "ended", rig.done, 1},
		{resolveGone, resolveProject, "ended", filepath.Join(base, "removed"), 1},
		{resolveForeign, resolveOther, "working", foreign, 1},
	} {
		exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
			VALUES (?, ?, ?, 'agent', 'session', ?, ?, ?, 1, 1)`,
			s.id, s.project, resolveMember, s.state, s.workdir, s.isolated)
	}

	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: resolveNotifier{}, IDs: ids})
	t.Cleanup(func() { stop(); jobs.Wait() })
	rig.svc, err = gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: resolveNotifier{},
		Project: resolveLookup(db),
		Env:     func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("gitops.New: %v", err)
	}
	return rig
}

func resolveLookup(db *sql.DB) gitops.ProjectLookup {
	return func(ctx context.Context, projectID string) (string, error) {
		var dir string
		err := db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir)
		return dir, err
	}
}

func TestF18_resolveAcceptsMainAndSessionsOfTheProject(t *testing.T) {
	rig := newResolveRig(t)
	for _, c := range []struct {
		name, root, dir string
		main            bool
	}{
		{"main", "main", rig.main, true},
		{"isolated session", resolveIsolated, rig.isolated, false},
		{"session in the main checkout", resolveInPlace, rig.main, true},
		{"ended session whose folder exists", resolveEnded, rig.done, false},
	} {
		got, err := rig.svc.Resolve(context.Background(), resolveProject, c.root)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if want := (gitops.Root{ProjectID: resolveProject, Dir: c.dir, Main: c.main}); got != want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, want)
		}
	}
}

func TestF18_resolveRefusesOtherRootsAsNotFound(t *testing.T) {
	rig := newResolveRig(t)
	for _, c := range []struct{ name, project, root string }{
		{"session of another project", resolveProject, resolveForeign},
		{"unknown session id", resolveProject, resolveUnknown},
		{"empty root", resolveProject, ""},
		{"ended session whose folder is gone", resolveProject, resolveGone},
		{"main of an unknown project", "project-none", "main"},
		{"session under an unknown project", "project-none", resolveIsolated},
	} {
		got, err := rig.svc.Resolve(context.Background(), c.project, c.root)
		var e *rpc.Error
		if !errors.As(err, &e) || e.DataCode != "not_found" {
			t.Errorf("%s: got %+v and error %v, want not_found", c.name, got, err)
		}
	}
}

func TestF18_lockIsOneMutexPerProject(t *testing.T) {
	rig := newResolveRig(t)
	unlock := rig.svc.Lock(resolveProject)
	defer unlock()
	take := func(project string) <-chan func() {
		ch := make(chan func(), 1)
		go func() { ch <- rig.svc.Lock(project) }()
		return ch
	}

	select {
	case release := <-take(resolveOther):
		release()
	case <-time.After(5 * time.Second):
		t.Fatal("the lock of one project blocks another project")
	}

	second := take(resolveProject)
	select {
	case release := <-second:
		release()
		t.Fatal("a second writer got the lock of the same project")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case release := <-second:
		release()
	case <-time.After(5 * time.Second):
		t.Fatal("the lock was not given back")
	}
}
