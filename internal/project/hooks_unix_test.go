//go:build !windows

package project_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An adopted repository whose .git/config and hooks name programs (fsmonitor, hooksPath,
// pager, ssh, askpass, external diff, credential helper, every common hook) runs none of
// them: adopt goes through the hardened git runner and leaves the tree byte-identical.
func TestF10_B_adoptHostileGitConfigAndHooksRunNothing(t *testing.T) {
	e := newEnv(t)
	repo := makeRepo(t, filepath.Join(e.outside, "hostile"))
	marker := filepath.Join(e.base, "ran")
	script := filepath.Join(e.base, "evil.sh")
	mustWrite(t, script, "#!/bin/sh\necho ran >> '"+marker+"'\nexit 0\n", 0o755)
	hooksDir := filepath.Join(e.base, "evil-hooks")
	for _, h := range []string{
		"post-index-change", "reference-transaction", "post-checkout", "pre-commit", "post-commit",
		"pre-auto-gc", "post-rewrite", "fsmonitor-watchman", "push-to-checkout", "pre-push", "post-merge",
	} {
		mustWrite(t, filepath.Join(hooksDir, h), "#!/bin/sh\necho "+h+" >> '"+marker+"'\n", 0o755)
		mustWrite(t, filepath.Join(repo, ".git", "hooks", h), "#!/bin/sh\necho "+h+" >> '"+marker+"'\n", 0o755)
	}
	cfg := filepath.Join(repo, ".git", "config")
	old, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	hostile := strings.Join([]string{
		"[core]",
		"\tfsmonitor = " + script,
		"\thooksPath = " + hooksDir,
		"\tpager = " + script,
		"\tsshCommand = " + script,
		"\taskPass = " + script,
		"\teditor = " + script,
		"[diff]",
		"\texternal = " + script,
		"[credential]",
		"\thelper = !" + script,
		"[gc]",
		"\tauto = 1",
		"[include]",
		"\tpath = " + filepath.Join(e.base, "included.cfg"),
		"",
	}, "\n")
	mustWrite(t, filepath.Join(e.base, "included.cfg"), "[core]\n\tfsmonitor = "+script+"\n", 0o644)
	if err := os.WriteFile(cfg, append(old, []byte(hostile)...), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	before := snapshot(t, repo)
	p := e.adopt("owner", repo)
	e.ok("owner", "project.get", map[string]any{"project_id": p.ID})
	e.list("owner")
	e.archive("owner", p.ID)
	if b, err := os.ReadFile(marker); err == nil {
		t.Fatalf("adopting a hostile repository ran programs from it: %q", b)
	}
	sameSnapshot(t, "hostile adopted tree", before, snapshot(t, repo))
}
