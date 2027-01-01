package project_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/test/harness"
)

// F-10 AC2: adopting leaves every byte of the tree, .git included, as it was (no index
// refresh, no lock files, no project file written).
func TestF10_A2_adoptLeavesTreeByteIdentical(t *testing.T) {
	e := newEnv(t)
	repo := makeRepo(t, filepath.Join(e.outside, "repo"))
	before := snapshot(t, repo)
	p := e.adopt("owner", repo)
	e.ok("owner", "project.get", map[string]any{"project_id": p.ID})
	e.list("owner")
	sameSnapshot(t, "adopted tree", before, snapshot(t, repo))
	if _, err := os.Stat(filepath.Join(repo, ".git", "index.lock")); err == nil {
		t.Fatal("adopt left .git/index.lock behind")
	}
}

// F-10 AC2: the adopted project appears in project.list, adopted, at its canonical path.
// The address of the remote is kept when a folder is adopted, for GitHub's pull requests and
// runs, but never a password in it, and never one that git could be made to run something with.
func TestF10_B_adoptKeepsTheRemoteAddressWithoutItsPassword(t *testing.T) {
	for i, x := range []struct{ origin, want string }{
		{"https://github.com/octo/widget.git", "https://github.com/octo/widget.git"},
		{"https://octo:do-not-store@github.com/octo/widget.git", "https://github.com/octo/widget.git"},
		{"git@github.com:octo/widget.git", "git@github.com:octo/widget.git"},
		{"ext::sh -c do-not-store", ""},
		{"", ""},
	} {
		e := newEnv(t)
		dir := filepath.Join(t.TempDir(), "widget"+strconv.Itoa(i))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "init", "-q", "-b", "main")
		if x.origin != "" {
			mustGit(t, dir, "config", "remote.origin.url", x.origin)
		}
		p, got := e.adopt("owner", dir), ""
		if p.RemoteURL != nil {
			got = *p.RemoteURL
		}
		if got != x.want || (x.want == "") != (p.RemoteURL == nil) {
			t.Errorf("remote_url after adopting a folder with origin %d is %q, want %q", i, got, x.want)
		}
	}
}

func TestF10_A2_adoptedProjectAppearsInList(t *testing.T) {
	e := newEnv(t)
	repo := makeRepo(t, filepath.Join(e.outside, "repo"))
	link := filepath.Join(e.base, "via-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	p := e.adopt("owner", link)
	if !p.Adopted || p.DefaultBranch == "" || p.ArchivedAt != nil || p.CreatedAt != t0.UnixMilli() {
		t.Fatalf("adopted project = %+v", p)
	}
	checkSafeSlug(t, p.Slug)
	got, ok := e.list("owner")[p.ID]
	if !ok {
		t.Fatalf("adopted project %s missing from project.list", p.ID)
	}
	if !sameProject(got, p) {
		t.Fatalf("list row = %+v, create result = %+v", got, p)
	}
	var path string
	var adopted int
	if err := e.db.QueryRow(`SELECT path, adopted FROM projects WHERE id = ?`, p.ID).Scan(&path, &adopted); err != nil {
		t.Fatalf("project row: %v", err)
	}
	if path != canon(t, repo) || adopted != 1 {
		t.Fatalf("row path %q adopted %d, want canonical %q and 1", path, adopted, canon(t, repo))
	}
}

// F-10 AC3: a path that is not a git work tree is invalid_argument naming git, and nothing
// is created there or in the database.
func TestF10_A3_notAGitRepoInvalidArgumentWithReason(t *testing.T) {
	e := newEnv(t)
	plain := filepath.Join(e.outside, "plain")
	mustWrite(t, filepath.Join(plain, "readme.txt"), "hello\n", 0o644)
	bare := filepath.Join(e.outside, "bare.git")
	mustMkdir(t, bare)
	mustGit(t, bare, "init", "-q", "--bare")
	repo := makeRepo(t, filepath.Join(e.outside, "repo"))
	file := filepath.Join(e.outside, "file.txt")
	mustWrite(t, file, "x\n", 0o644)
	before := snapshot(t, e.outside)
	for name, path := range map[string]string{
		"plain folder": plain, "bare repository": bare, "inside .git": filepath.Join(repo, ".git"),
	} {
		t.Run(name, func(t *testing.T) {
			err := e.fail("owner", "project.create", map[string]any{"source": "adopt", "path": path}, "invalid_argument")
			if !strings.Contains(strings.ToLower(err.Message), "git") {
				t.Fatalf("reason %q does not say the folder is not a git repository", err.Message)
			}
		})
	}
	for name, path := range map[string]string{"missing": filepath.Join(e.outside, "missing"), "regular file": file} {
		t.Run(name, func(t *testing.T) {
			if err := e.fail("owner", "project.create", map[string]any{"source": "adopt", "path": path}, "invalid_argument"); err.Message == "" {
				t.Fatal("invalid_argument without a reason")
			}
		})
	}
	sameSnapshot(t, "refused folders", before, snapshot(t, e.outside))
	if n := e.rowCount(); n != 0 {
		t.Fatalf("%d project rows after refused adopts, want 0", n)
	}
}

// F-10 AC3: on a hosted server a path outside the user's home is invalid_argument naming
// home, decided on the canonical path, so no symlink, dot-dot or name prefix gets around it.
func TestF10_A3_hostedOutsideHomeInvalidArgument(t *testing.T) {
	e := newEnv(t, func(c *project.Config) { c.Hosted = true })
	outside := makeRepo(t, filepath.Join(e.outside, "repo"))
	sibling := makeRepo(t, filepath.Join(e.base, "home-evil", "repo"))
	inside := makeRepo(t, filepath.Join(e.home, "code", "repo"))
	for _, l := range [][2]string{
		{outside, filepath.Join(e.home, "link-repo")},
		{e.outside, filepath.Join(e.home, "link-dir")},
		{makeRepo(t, filepath.Join(e.home, "code", "linked")), filepath.Join(e.home, "link-inside")},
	} {
		if err := os.Symlink(l[0], l[1]); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	}
	for name, path := range map[string]string{
		"outside":              outside,
		"name prefix of home":  sibling,
		"symlink inside home":  filepath.Join(e.home, "link-repo"),
		"through a linked dir": filepath.Join(e.home, "link-dir", "repo"),
		"dot-dot out of home":  e.home + string(filepath.Separator) + "code" + string(filepath.Separator) + ".." + string(filepath.Separator) + ".." + string(filepath.Separator) + "outside" + string(filepath.Separator) + "repo",
	} {
		t.Run(name, func(t *testing.T) {
			err := e.fail("owner", "project.create", map[string]any{"source": "adopt", "path": path}, "invalid_argument")
			if !strings.Contains(strings.ToLower(err.Message), "home") {
				t.Fatalf("reason %q does not say the path is outside the home folder", err.Message)
			}
		})
	}
	if n := e.rowCount(); n != 0 {
		t.Fatalf("%d project rows after refused adopts, want 0", n)
	}
	e.adopt("owner", inside)
	e.adopt("owner", makeRepo(t, filepath.Join(e.home, "other")))
	e.adopt("owner", filepath.Join(e.home, "link-inside"))

	self := newEnv(t)
	self.adopt("owner", makeRepo(t, filepath.Join(self.outside, "repo")))
}

// F-10 AC3: hostile adopt paths are invalid_argument and create nothing.
func TestF10_A3_hostileAdoptPathsInvalidArgument(t *testing.T) {
	e := newEnv(t)
	repo := makeRepo(t, filepath.Join(e.outside, "repo"))
	before := snapshot(t, e.base)
	for name, path := range map[string]string{
		"empty":           "",
		"relative":        filepath.Join("outside", "repo"),
		"dot-dot":         "..",
		"nul suffix":      repo + "\x00" + string(filepath.Separator) + "etc",
		"leading dash":    "-c",
		"tilde":           "~",
		"file url":        "file://" + filepath.ToSlash(repo),
		"option injected": "--git-dir=" + filepath.Join(repo, ".git"),
	} {
		t.Run(name, func(t *testing.T) {
			e.fail("owner", "project.create", map[string]any{"source": "adopt", "path": path}, "invalid_argument")
		})
	}
	sameSnapshot(t, "test folders", before, snapshot(t, e.base))
	if n := e.rowCount(); n != 0 {
		t.Fatalf("%d project rows after hostile adopts, want 0", n)
	}
}

// F-10 Behavior: archiving hides a project (archived_at set, so it leaves the default list,
// which shows rows with archived_at null), never deletes a file, refuses further changes and
// runs the archive callbacks.
func TestF10_B_archiveHidesFromDefaultListNeverDeletesFiles(t *testing.T) {
	e := newEnv(t)
	var hooked []string
	e.svc.OnArchive(func(_ context.Context, projectID string) { hooked = append(hooked, projectID) })
	repo := makeRepo(t, filepath.Join(e.outside, "repo"))
	adopted := e.adopt("owner", repo)
	empty := e.createEmpty("owner", "keep")
	mustWrite(t, filepath.Join(e.root, empty.Slug, "work.txt"), "work\n", 0o644)
	repoBefore, emptyBefore := snapshot(t, repo), snapshot(t, filepath.Join(e.root, empty.Slug))

	e.clk.Advance(5 * time.Second)
	want := t0.Add(5 * time.Second).UnixMilli()
	for _, p := range []proj{adopted, empty} {
		got := e.archive("admin", p.ID)
		if got.ArchivedAt == nil || *got.ArchivedAt != want {
			t.Fatalf("archive result archived_at = %v, want %d", got.ArchivedAt, want)
		}
	}
	sameSnapshot(t, "archived adopted tree", repoBefore, snapshot(t, repo))
	sameSnapshot(t, "archived empty project", emptyBefore, snapshot(t, filepath.Join(e.root, empty.Slug)))
	var defaultList []string
	for id, p := range e.list("owner") {
		if p.ArchivedAt == nil {
			defaultList = append(defaultList, id)
		}
	}
	if len(defaultList) != 0 {
		t.Fatalf("default list (archived_at null) still holds %v", defaultList)
	}
	if n := e.rowCount(); n != 2 {
		t.Fatalf("%d project rows after archive, want 2 (archive never deletes the row)", n)
	}
	if !slices.Equal(hooked, []string{adopted.ID, empty.ID}) {
		t.Fatalf("archive callbacks got %v, want %v", hooked, []string{adopted.ID, empty.ID})
	}
	e.fail("owner", "project.archive", map[string]any{"project_id": adopted.ID}, "failed_precondition")
	e.fail("owner", "project.update", map[string]any{"project_id": empty.ID, "landing": "pr"}, "failed_precondition")
	if len(hooked) != 2 {
		t.Fatalf("a refused archive ran the callbacks again: %v", hooked)
	}
}

// F-10 Behavior: archived projects stay in project.list with their archived_at.
func TestF10_B_archivedListedWithArchivedAt(t *testing.T) {
	e := newEnv(t)
	a := e.createEmpty("owner", "alpha")
	b := e.createEmpty("owner", "beta")
	e.clk.Advance(time.Minute)
	e.archive("owner", a.ID)
	l := e.list("owner")
	if len(l) != 2 {
		t.Fatalf("project.list has %d rows, want 2", len(l))
	}
	if got := l[a.ID].ArchivedAt; got == nil || *got != t0.Add(time.Minute).UnixMilli() {
		t.Fatalf("archived row archived_at = %v, want %d", got, t0.Add(time.Minute).UnixMilli())
	}
	if l[b.ID].ArchivedAt != nil {
		t.Fatalf("live row archived_at = %v, want null", *l[b.ID].ArchivedAt)
	}
	got := e.projectOf(e.ok("owner", "project.get", map[string]any{"project_id": a.ID}))
	if got.ArchivedAt == nil {
		t.Fatal("project.get of an archived project has archived_at null")
	}
}

// F-10 Behavior and SPEC 4.6: owner and admin list every project; member and viewer only
// rows with a project_access row, archived ones included.
func TestF10_B_memberAndViewerSeeOnlyProjectAccessRows(t *testing.T) {
	e := newEnv(t)
	p1 := e.insertProject("one", "alice")
	p2 := e.insertProject("two", "vera")
	p3 := e.insertProject("three", "alice", "vera")
	e.archive("owner", p3)
	all := []string{p1, p2, p3}
	for who, want := range map[string][]string{
		"owner": all, "admin": all, "alice": {p1, p3}, "vera": {p2, p3}, "carol": nil,
	} {
		var got []string
		for id := range e.list(who) {
			got = append(got, id)
		}
		slices.Sort(got)
		w := slices.Clone(want)
		slices.Sort(w)
		if !slices.Equal(got, w) {
			t.Errorf("project.list as %s = %v, want %v", who, got, w)
		}
	}
}

// SPEC 4.6 and 6.2 through the real router: every read and write path checks access.
func TestF10_B_accessEveryPathThroughRouter(t *testing.T) {
	e := newEnv(t)
	shared := e.insertProject("shared", "alice", "vera")
	private := e.insertProject("private")
	get := func(id string) map[string]any { return map[string]any{"project_id": id} }
	for _, who := range []string{"owner", "admin", "alice", "vera"} {
		e.projectOf(e.ok(who, "project.get", get(shared)))
	}
	for _, who := range []string{"owner", "admin"} {
		e.projectOf(e.ok(who, "project.get", get(private)))
	}
	for _, who := range []string{"alice", "vera", "carol"} {
		e.fail(who, "project.get", get(private), "permission_denied")
	}
	e.fail("carol", "project.get", get(shared), "permission_denied")
	unknown := e.ids.ULID()
	e.fail("alice", "project.get", get(unknown), "permission_denied")
	if a := e.call("owner", "project.get", get(unknown)); a.Error == nil ||
		(a.Error.Data.Code != "permission_denied" && a.Error.Data.Code != "not_found") {
		t.Fatalf("project.get of an unknown id as owner = %+v %s", a.Error, a.Result)
	}
	for _, who := range []string{"alice", "vera", "carol"} {
		e.fail(who, "project.update", map[string]any{"project_id": shared, "landing": "pr"}, "permission_denied")
		e.fail(who, "project.archive", get(shared), "permission_denied")
		e.fail(who, "project.create", map[string]any{"source": "empty", "name": "nope"}, "permission_denied")
	}
	if got := entries(t, e.root); !slices.Equal(got, []string{"private", "shared"}) {
		t.Fatalf("workspace root holds %v after refused creates", got)
	}
	var landing string
	var archived *int64
	if err := e.db.QueryRow(`SELECT landing, archived_at FROM projects WHERE id = ?`, shared).Scan(&landing, &archived); err != nil {
		t.Fatalf("row: %v", err)
	}
	if landing != "queue" || archived != nil {
		t.Fatalf("refused calls changed the row: landing %q archived_at %v", landing, archived)
	}
	if p := e.projectOf(e.ok("admin", "project.update", map[string]any{"project_id": private, "landing": "pr"})); p.Landing != "pr" {
		t.Fatalf("admin update landing = %q", p.Landing)
	}
	e.ok("owner", "project.update", map[string]any{"project_id": shared, "landing": "pr"})
	e.archive("admin", private)
	e.archive("owner", shared)
	e.createEmpty("admin", "by-admin")
}

// F-10 edge case: a slug or path collision gets -2, -3, counting archived rows and folders
// that already exist in the workspace root; slugs stay within 40 characters.
func TestF10_B_slugSuffixOnCollisionIncludingArchivedAndExistingDir(t *testing.T) {
	e := newEnv(t)
	first := e.createEmpty("owner", "app")
	if first.Slug != "app" {
		t.Fatalf("slug = %q, want app", first.Slug)
	}
	e.archive("owner", first.ID)
	if p := e.createEmpty("owner", "app"); p.Slug != "app-2" {
		t.Fatalf("slug after an archived collision = %q, want app-2", p.Slug)
	}
	if p := e.createEmpty("owner", "app"); p.Slug != "app-3" {
		t.Fatalf("third slug = %q, want app-3", p.Slug)
	}
	if p := e.adopt("owner", makeRepo(t, filepath.Join(e.outside, "app"))); p.Slug != "app-4" {
		t.Fatalf("adopted folder named app got slug %q, want app-4", p.Slug)
	}

	existing := filepath.Join(e.root, "web")
	mustWrite(t, filepath.Join(existing, "mine.txt"), "not a project\n", 0o644)
	before := snapshot(t, existing)
	if p := e.createEmpty("owner", "web"); p.Slug != "web-2" {
		t.Fatalf("slug with an existing folder = %q, want web-2", p.Slug)
	}
	sameSnapshot(t, "existing folder", before, snapshot(t, existing))
	if _, err := os.Stat(filepath.Join(e.root, "web-2", ".git")); err != nil {
		t.Fatalf("web-2 is not a repository: %v", err)
	}

	long := strings.Repeat("a", 60)
	l1, l2 := e.createEmpty("owner", long), e.createEmpty("owner", long)
	checkSafeSlug(t, l1.Slug)
	checkSafeSlug(t, l2.Slug)
	if l1.Slug == l2.Slug || !strings.HasSuffix(l2.Slug, "-2") {
		t.Fatalf("long-name slugs %q and %q, want distinct with -2 on the second", l1.Slug, l2.Slug)
	}
}

// PROJECTS-DEFAULTS: an empty project is <root>/<slug>, git init -b main, and one commit
// without files in the member's name, from which a session can start.
func TestF10_B_emptyProjectInitBMainWithAFirstCommit(t *testing.T) {
	var asked string
	e := newEnv(t, func(c *project.Config) {
		c.Identity = func(_ context.Context, memberID string) (string, string, error) {
			asked = memberID
			return "Ada", "ada@example.invalid", nil
		}
	})
	p := e.createEmpty("owner", "fresh")
	if p.Slug != "fresh" || p.Adopted || p.DefaultBranch != "main" || p.Landing != "queue" ||
		p.RemoteURL != nil || p.ArchivedAt != nil || p.SessionsActive != 0 || p.CreatedAt != t0.UnixMilli() {
		t.Fatalf("empty project = %+v", p)
	}
	dir := filepath.Join(e.root, "fresh")
	if head := mustGit(t, dir, "symbolic-ref", "HEAD"); head != "refs/heads/main" {
		t.Fatalf("HEAD = %q, want refs/heads/main", head)
	}
	if top := mustGit(t, dir, "rev-parse", "--show-toplevel"); canon(t, top) != canon(t, dir) {
		t.Fatalf("toplevel %q, want %q", top, dir)
	}
	if got := mustGit(t, dir, "log", "--all", "--format=%an <%ae> %cn <%ce> %s"); got !=
		"Ada <ada@example.invalid> Ada <ada@example.invalid> Initial commit" {
		t.Fatalf("commits %q, want one of the member", got)
	}
	if asked == "" {
		t.Fatal("the name of no member was asked for")
	}
	if files := mustGit(t, dir, "ls-tree", "-r", "HEAD"); files != "" {
		t.Fatalf("the first commit holds %q, want no files", files)
	}
	if refs := mustGit(t, dir, "for-each-ref", "--format=%(refname)"); refs != "refs/heads/main" {
		t.Fatalf("refs %q, want only the default branch", refs)
	}
	if got := entries(t, dir); !slices.Equal(got, []string{".git"}) {
		t.Fatalf("empty project holds %v, want only .git", got)
	}
	var path string
	if err := e.db.QueryRow(`SELECT path FROM projects WHERE id = ?`, p.ID).Scan(&path); err != nil || canon(t, path) != canon(t, dir) {
		t.Fatalf("row path %q (%v), want %q", path, err, dir)
	}
}

// Without a name for the member the commit is still made, in the server's own name.
func TestF10_B_theFirstCommitDoesNotNeedAName(t *testing.T) {
	failing := func(c *project.Config) {
		c.Identity = func(context.Context, string) (string, string, error) { return "", "", errors.New("no name") }
	}
	for what, mods := range map[string][]func(*project.Config){"none": nil, "failing": {failing}} {
		e := newEnv(t, mods...)
		e.createEmpty("owner", "fresh")
		got := mustGit(t, filepath.Join(e.root, "fresh"), "log", "--format=%an <%ae>")
		if want := brand.Name + " <" + brand.Slug + "@localhost>"; got != want {
			t.Errorf("%s: author %q, want %q", what, got, want)
		}
	}
}

// A repository that is only adopted gets no commit of the server.
func TestF10_B_anAdoptedRepositoryWithoutCommitsStaysSo(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.home, "mine")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "init", "-b", "main")
	e.adopt("owner", dir)
	if out, err := gitT(t, dir, "rev-parse", "--verify", "-q", "HEAD"); err == nil {
		t.Fatalf("HEAD resolves to %q, want no commit", out)
	}
}

// project.update sets only projects.landing; the schema refuses every other field.
func TestF10_B_updateOnlyLanding(t *testing.T) {
	e := newEnv(t)
	p := e.createEmpty("owner", "settings")
	got := e.projectOf(e.ok("owner", "project.update", map[string]any{"project_id": p.ID, "landing": "pr"}))
	if got.Landing != "pr" {
		t.Fatalf("update result landing = %q, want pr", got.Landing)
	}
	got.Landing = p.Landing
	if !sameProject(got, p) {
		t.Fatalf("update changed more than landing: %+v -> %+v", p, got)
	}
	if g := e.projectOf(e.ok("owner", "project.get", map[string]any{"project_id": p.ID})); g.Landing != "pr" {
		t.Fatalf("project.get landing = %q, want pr", g.Landing)
	}
	for name, params := range map[string]map[string]any{
		"name":         {"project_id": p.ID, "landing": "queue", "name": "renamed"},
		"slug":         {"project_id": p.ID, "landing": "queue", "slug": "renamed"},
		"path":         {"project_id": p.ID, "landing": "queue", "path": e.outside},
		"bad landing":  {"project_id": p.ID, "landing": "merge"},
		"landing only": {"landing": "queue"},
		"archived_at":  {"project_id": p.ID, "landing": "queue", "archived_at": 1},
	} {
		t.Run(name, func(t *testing.T) {
			e.fail("owner", "project.update", params, "invalid_argument")
		})
	}
	var name, slug, path, landing string
	if err := e.db.QueryRow(`SELECT name, slug, path, landing FROM projects WHERE id = ?`, p.ID).Scan(&name, &slug, &path, &landing); err != nil {
		t.Fatalf("row: %v", err)
	}
	if name != p.Name || slug != p.Slug || canon(t, path) != canon(t, filepath.Join(e.root, p.Slug)) || landing != "pr" {
		t.Fatalf("row after refused updates: name %q slug %q path %q landing %q", name, slug, path, landing)
	}
	if _, err := os.Stat(filepath.Join(e.root, p.Slug, brand.ProjectFile)); err == nil {
		t.Fatal("project.update wrote the project file; landing lives in projects.landing")
	}
}

// Hostile project names: either a safe slug with its folder directly in the workspace root,
// or invalid_argument; nothing is ever created outside the workspace root.
func TestF10_B_hostileNamesDeriveSafeSlugAndDir(t *testing.T) {
	e := newEnv(t)
	names := []string{
		"../escape", "../../escape2", "/abs/evil", "a\x00b", strings.Repeat("x", 300), "ｐｒｏｊｅｃｔ",
		"proj\u202ecod", "CON", "nul", "Com1", "lpt9", ".", "..", "-rf", "--help", "a/b", `a\b`, "   ", "",
		"Ünïcödé", "my project!", ".git", "café", "аpp", "x:y", "trailing.",
	}
	outsideBefore := snapshot(t, e.outside)
	baseBefore := entries(t, e.base)
	created := map[string]bool{}
	for _, name := range names {
		a := e.call("owner", "project.create", map[string]any{"source": "empty", "name": name})
		if a.Error != nil {
			if a.Error.Data.Code != "invalid_argument" {
				t.Errorf("name %q: error %s, want invalid_argument or success", name, a.Error.Data.Code)
			}
			continue
		}
		p := e.projectOf(a.Result)
		checkSafeSlug(t, p.Slug)
		if created[p.Slug] {
			t.Errorf("name %q reused slug %q", name, p.Slug)
		}
		created[p.Slug] = true
		var path string
		if err := e.db.QueryRow(`SELECT path FROM projects WHERE id = ?`, p.ID).Scan(&path); err != nil {
			t.Fatalf("row: %v", err)
		}
		if filepath.Dir(canon(t, path)) != canon(t, e.root) || filepath.Base(path) != p.Slug {
			t.Errorf("name %q: folder %q is not <root>/%s", name, path, p.Slug)
		}
	}
	var stray []string
	for _, n := range entries(t, e.root) {
		if !created[n] {
			stray = append(stray, n)
		}
	}
	if len(stray) > 0 {
		t.Errorf("workspace root holds entries no project owns: %v", stray)
	}
	if got := entries(t, e.base); !slices.Equal(got, baseBefore) {
		t.Errorf("entries next to the workspace root changed: %v -> %v", baseBefore, got)
	}
	sameSnapshot(t, "outside folder", outsideBefore, snapshot(t, e.outside))
	if _, err := os.Lstat(filepath.Join(filepath.Dir(e.base), "escape2")); err == nil {
		t.Error("a name escaped two levels above the workspace root")
	}
}

// Clone sources belong to S58: until then project.create refuses them and writes nothing.
func TestF10_B_cloneSourcesRefusedUntilImplemented(t *testing.T) {
	e := newEnv(t)
	for _, params := range []map[string]any{
		{"source": "url", "url": "https://example.invalid/repo.git"},
		{"source": "github", "repo": "someone/repo"},
	} {
		a := e.call("owner", "project.create", params)
		if a.Error == nil || (a.Error.Data.Code != "unavailable" && a.Error.Data.Code != "failed_precondition") {
			t.Fatalf("create %v = %+v %s, want unavailable or failed_precondition", params, a.Error, a.Result)
		}
	}
	if got := entries(t, e.root); len(got) != 0 || e.rowCount() != 0 {
		t.Fatalf("refused clones left %v and %d rows", got, e.rowCount())
	}
}

// PROJECTS-DEFAULTS: only shell is read from the project file; unknown keys and invalid JSON
// are ignored with one warning, never fatal.
func TestF10_B_projectFileOnlyShellUnknownAndInvalidIgnored(t *testing.T) {
	warnings := func(buf *bytes.Buffer) int {
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var rec map[string]any
			if line != "" && json.Unmarshal([]byte(line), &rec) == nil && rec["level"] == "WARN" {
				n++
			}
		}
		return n
	}
	for name, tc := range map[string]struct {
		content   *string
		wantShell string
		wantWarn  int
	}{
		"missing":     {nil, "", 0},
		"shell":       {ptr(`{"schema":1,"shell":"zsh"}`), "zsh", 0},
		"unknown key": {ptr(`{"schema":1,"shell":"bash","bogus_key":"value-not-logged"}`), "bash", 1},
		"invalid":     {ptr(`{"shell": "zsh",,`), "", 1},
		"not object":  {ptr(`["shell","zsh"]`), "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.content != nil {
				mustWrite(t, filepath.Join(dir, brand.ProjectFile), *tc.content, 0o644)
			}
			var buf bytes.Buffer
			s := project.LoadSettings(dir, slog.New(slog.NewJSONHandler(&buf, nil)))
			if s.Shell != tc.wantShell {
				t.Errorf("Shell = %q, want %q", s.Shell, tc.wantShell)
			}
			if got := warnings(&buf); got != tc.wantWarn {
				t.Errorf("%d warnings, want %d: %s", got, tc.wantWarn, buf.String())
			}
			if strings.Contains(buf.String(), "value-not-logged") {
				t.Error("the warning quotes project file values")
			}
		})
	}
}

func ptr(s string) *string { return &s }

// The daemon's project module (wire_project.go) serves project.* over a real connection.
func TestF10_B_projectModuleServesMethodsOverTheWire(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var mods []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderProject {
			mods = append(mods, m)
		}
	}
	if len(mods) != 1 {
		t.Fatalf("%d daemon modules at OrderProject, want 1", len(mods))
	}
	rig := harness.Start(t, harness.Options{Modules: mods})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, d := range []*harness.Device{rig.PairOwner(t), rig.PairMember(t, "viewer")} {
		raw, err := rig.Dial(t, d).Call(ctx, "project.list", map[string]any{}, nil)
		if err != nil {
			t.Fatalf("project.list over the wire: %v", err)
		}
		var r struct {
			Projects []json.RawMessage `json:"projects"`
		}
		if err := json.Unmarshal(raw, &r); err != nil || r.Projects == nil || len(r.Projects) != 0 {
			t.Fatalf("project.list = %s, want an empty projects array", raw)
		}
	}
}
