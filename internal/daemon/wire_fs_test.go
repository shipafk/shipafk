package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// fsRig is the real daemon with the project, fs and terminal modules (the terminal module
// owns the session_id resolver over the sessions table).
type fsRig struct {
	t      *testing.T
	rig    *harness.Rig
	owner  *harness.Device
	viewer *harness.Device
	member *harness.Device
	base   string
}

func newFSRig(t *testing.T) *fsRig {
	t.Helper()
	rig := harness.Start(t, harness.Options{Modules: []daemon.Module{
		moduleAt(t, daemon.OrderProject, "the project module of wire_project.go"),
		moduleAt(t, daemon.OrderFS, "the fs module of wire_fs.go"),
		moduleAt(t, daemon.OrderTerminal, "the terminal module of wire_terminal.go"),
	}})
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &fsRig{t: t, rig: rig, base: base}
	r.owner = rig.PairOwner(t)
	r.viewer = rig.PairMember(t, "viewer")
	r.member = rig.PairMember(t, "member")
	return r
}

func (r *fsRig) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := r.rig.DB.Exec(q, args...); err != nil {
		r.t.Fatalf("exec %q: %v", q, err)
	}
}

func (r *fsRig) project(id, slug, path string) {
	r.t.Helper()
	r.exec(`INSERT INTO projects(id, slug, name, path, adopted, default_branch, created_at) VALUES (?,?,?,?,1,'main',1765000000000)`,
		id, slug, slug, path)
}

func (r *fsRig) session(id, projectID, workdir string) {
	r.t.Helper()
	r.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?,?,?,'agent','s','working',?,1,1765000000000,1765000000000)`, id, projectID, r.owner.MemberID, workdir)
}

// call returns the result or the error data code.
func (r *fsRig) call(d *harness.Device, method string, params map[string]any) (json.RawMessage, string) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := d.Client.Call(ctx, method, params, nil)
	if err == nil {
		return raw, ""
	}
	var ce *client.CallError
	if !errors.As(err, &ce) {
		r.t.Fatalf("%s: %v", method, err)
	}
	return nil, ce.DataCode
}

func (r *fsRig) listNames(d *harness.Device, projectID, root string) []string {
	r.t.Helper()
	raw, code := r.call(d, "fs.list", map[string]any{"project_id": projectID, "root": root, "path": ""})
	if code != "" {
		r.t.Fatalf("fs.list %s: %s", root, code)
	}
	var res struct {
		Entries []struct {
			Name string `json:"name"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, e := range res.Entries {
		out = append(out, e.Name)
	}
	return out
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

var (
	fsP1 = "01J" + strings.Repeat("C", 23)
	fsP2 = "01J" + strings.Repeat("D", 23)
	fsP3 = "01J" + strings.Repeat("E", 23)
)

const (
	fsS1 = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" // P1, worktree under <data>/worktrees
	fsS2 = "bbbbbbbb-bbbb-4bbb-9bbb-bbbbbbbbbbbb" // P2
	fsS3 = "cccccccc-cccc-4ccc-accc-cccccccccccc" // P1, workdir = the data directory
)

// The RootResolver of wire_fs.go reads the projects and sessions tables: main is the
// project folder, a session root must be a session of the same project, and the data
// directory (or a root containing it) is never readable (D-59), while a worktree under
// <data>/worktrees is.
func TestF11_B_sessionRootMustBelongToProjectOnTheWire(t *testing.T) {
	r := newFSRig(t)
	data, err := filepath.EvalSymlinks(r.rig.Layout.Data)
	if err != nil {
		t.Fatal(err)
	}
	main1, other := filepath.Join(r.base, "p1"), filepath.Join(r.base, "p2")
	wt := filepath.Join(data, "worktrees", fsP1, "s1")
	mustWriteFile(t, filepath.Join(main1, "m.txt"), "m\n")
	mustWriteFile(t, filepath.Join(other, "o.txt"), "o\n")
	mustWriteFile(t, filepath.Join(wt, "w.txt"), "w\n")
	r.project(fsP1, "p1", main1)
	r.project(fsP2, "p2", other)
	r.project(fsP3, "p3", filepath.Dir(data)) // contains the data directory
	r.session(fsS1, fsP1, wt)
	r.session(fsS2, fsP2, other)
	r.session(fsS3, fsP1, data)

	if got := r.listNames(r.owner, fsP1, "main"); !slices.Equal(got, []string{"m.txt"}) {
		t.Errorf("P1 main = %q, want [m.txt]", got)
	}
	if got := r.listNames(r.owner, fsP2, fsS2); !slices.Equal(got, []string{"o.txt"}) {
		t.Errorf("P2 session = %q, want [o.txt]", got)
	}
	if got := r.listNames(r.owner, fsP1, fsS1); !slices.Equal(got, []string{"w.txt"}) {
		t.Errorf("P1 worktree session = %q, want [w.txt]", got)
	}
	for _, c := range []struct{ project, root string }{
		{fsP1, fsS2}, {fsP2, fsS1}, {fsP1, "dddddddd-dddd-4ddd-8ddd-dddddddddddd"},
		{fsP1, fsS3}, {fsP3, "main"},
	} {
		for _, m := range []string{"fs.list", "fs.read"} {
			if _, code := r.call(r.owner, m, map[string]any{"project_id": c.project, "root": c.root, "path": "x.txt"}); code != "permission_denied" {
				t.Errorf("%s %s/%s: %q, want permission_denied", m, c.project, c.root, code)
			}
		}
		if _, code := r.call(r.owner, "fs.search", map[string]any{"project_id": c.project, "root": c.root, "query": "x", "mode": "name", "limit": 10}); code != "permission_denied" {
			t.Errorf("fs.search %s/%s: %q, want permission_denied", c.project, c.root, code)
		}
	}
}

// Guards per role on the wire, and FS-SECRETS for a Viewer.
func TestF11_B_viewerDeniedDotEnvAndGitConfigOnTheWire(t *testing.T) {
	r := newFSRig(t)
	main1 := filepath.Join(r.base, "p1")
	val := r.rig.Secrets.Add(t, "env value", "wire-s3cr3t-"+strings.Repeat("z", 20))
	mustWriteFile(t, filepath.Join(main1, ".env"), "KEY="+val+"\n")
	mustWriteFile(t, filepath.Join(main1, ".git", "config"), "[core]\n")
	mustWriteFile(t, filepath.Join(main1, "ok.txt"), "ok\n")
	r.project(fsP1, "p1", main1)
	r.exec(`INSERT INTO project_access(project_id, member_id) VALUES (?,?)`, fsP1, r.viewer.MemberID)
	read := func(d *harness.Device, path string) string {
		_, code := r.call(d, "fs.read", map[string]any{"project_id": fsP1, "root": "main", "path": path})
		return code
	}
	for _, p := range []string{".env", ".git/config"} {
		if code := read(r.viewer, p); code != "permission_denied" {
			t.Errorf("viewer read %s: %q, want permission_denied", p, code)
		}
		if code := read(r.owner, p); code != "" {
			t.Errorf("owner read %s: %q", p, code)
		}
	}
	if code := read(r.viewer, "ok.txt"); code != "" {
		t.Errorf("viewer read ok.txt: %q", code)
	}
	if got := r.listNames(r.viewer, fsP1, "main"); slices.Contains(got, ".env") || !slices.Contains(got, "ok.txt") {
		t.Errorf("viewer list = %q: .env must be hidden, ok.txt shown", got)
	}
	if code := read(r.member, "ok.txt"); code != "permission_denied" {
		t.Errorf("member without access: %q, want permission_denied", code)
	}
}
