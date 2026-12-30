package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestF41_findNamesASession(t *testing.T) {
	h := newRunHarness(t)
	login := h.idle("Fix login")
	h.idle("fix logout")
	find := func(ref, dir string) (string, string) {
		v, err := h.s.Find(context.Background(), storeMember, ref, dir)
		if err != nil {
			return "", err.Error()
		}
		return v.Name, ""
	}
	tree := h.get(login.ID).Workdir
	if err := os.MkdirAll(filepath.Join(tree, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ ref, dir, name, refusal string }{
		{"Fix login", "", "Fix login", ""},
		{"fix logi", "", "Fix login", ""},
		{login.ID[:8], "", "Fix login", ""},
		{"fix", "", "", "Several sessions fit"},
		{"other", "", "", "no session called"},
		{"", filepath.Join(tree, "src"), "Fix login", ""},
		{"", h.dirs[storeProject], "", "Several sessions are running"},
	} {
		name, refusal := find(c.ref, c.dir)
		if name != c.name || !strings.Contains(refusal, c.refusal) || (c.refusal == "") != (refusal == "") {
			t.Errorf("Find(%q, %q) = %q, %q", c.ref, c.dir, name, refusal)
		}
	}
	if _, err := h.s.Find(context.Background(), "someone else", "Fix login", ""); err == nil {
		t.Error("another member's session was found")
	}
	id, _, ok, err := h.s.ProjectAt(context.Background(), filepath.Join(tree, "src"))
	if err != nil || !ok || id != storeProject {
		t.Errorf("ProjectAt a worktree = %q, %v, %v", id, ok, err)
	}
	if _, _, ok, _ := h.s.ProjectAt(context.Background(), filepath.Dir(h.dirs[storeProject])); ok {
		t.Error("the parent of a project is taken for the project")
	}
}

func TestF41_anAgentIsKnownByItsParents(t *testing.T) {
	h := newRunHarness(t)
	v := h.settled("agent")
	if _, err := h.s.cfg.DB.Exec(`UPDATE terminals SET pid = 500 WHERE id = ?`, h.get(v.ID).TerminalID); err != nil {
		t.Fatal(err)
	}
	parents := map[int]int{900: 800, 800: 500, 500: 1, 700: 600, 600: 1}
	for pid, want := range map[int]bool{900: true, 500: true, 700: false, 1: false, 0: false} {
		if got, err := h.s.FromAgent(context.Background(), pid, func(p int) int { return parents[p] }); err != nil || got != want {
			t.Errorf("FromAgent(%d) = %v, %v, want %v", pid, got, err, want)
		}
	}
	if _, err := h.s.FromAgent(context.Background(), 9, func(int) int { return 9 }); err == nil {
		t.Error("a circle of parents is trusted")
	}
}
