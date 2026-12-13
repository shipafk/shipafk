package project_test

import (
	"os"
	"path/filepath"
	"testing"
)

// F-10 Behavior and PROJECTS-DEFAULTS (path uniqueness incl. archived rows): a folder that
// is already a project, live or archived, cannot be adopted again, by its own path or by a
// symlink or dot-dot alias of it. Each refusal is failed_precondition, adds no row and
// leaves the tree as it was.
func TestF10_B_adoptSameFolderTwiceRefusedLiveArchivedAndAlias(t *testing.T) {
	e := newEnv(t)
	repo := makeRepo(t, filepath.Join(e.outside, "repo"))
	link := filepath.Join(e.base, "alias")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	aliases := map[string]string{
		"same path": repo,
		"symlink":   link,
		"dot-dot":   filepath.Join(repo, "sub") + string(filepath.Separator) + "..",
	}
	before := snapshot(t, repo)
	p := e.adopt("owner", repo)
	refuse := func(state string) {
		t.Helper()
		for name, path := range aliases {
			a := e.call("owner", "project.create", map[string]any{"source": "adopt", "path": path})
			if a.Error == nil || a.Error.Data.Code != "failed_precondition" || a.Error.Message == "" {
				t.Errorf("adopting the %s project again by %s: result %s error %+v, want failed_precondition with a reason", state, name, a.Result, a.Error)
			}
		}
		if n := e.rowCount(); n != 1 {
			t.Fatalf("%d project rows after adopting the %s project again, want 1", n, state)
		}
		sameSnapshot(t, "adopted tree", before, snapshot(t, repo))
	}
	refuse("live")
	e.archive("owner", p.ID)
	refuse("archived")
	if l := e.list("owner"); len(l) != 1 || l[p.ID].ArchivedAt == nil {
		t.Fatalf("project.list = %+v, want only the archived project %s", l, p.ID)
	}
}
