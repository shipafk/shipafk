//go:build integration

package test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// goMod is the part of `go mod edit -json` this test reads.
type goMod struct {
	Go      string
	Require []struct {
		Path, Version string
	}
	Tool []struct {
		Path string
	}
}

// F-02 pins (SPEC 3.2, 3.3): every module in go.mod and every tool directive is recorded
// in docs/VERSIONS.md on one line with the same version, so nothing floats unrecorded.
func TestF02_B_versionsDocRecordsEveryGoModRequireAndTool(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "mod", "edit", "-json")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go mod edit -json: %v", err)
	}
	var m goMod
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(filepath.Join(root, "docs", "VERSIONS.md"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(doc), "\n")

	// recorded reports whether one line of the doc holds both tokens.
	recorded := func(a, b string) bool {
		for _, l := range lines {
			var hasA, hasB bool
			for _, tok := range strings.Fields(l) {
				switch strings.Trim(tok, ".,;:()`|") {
				case a:
					hasA = true
				case b:
					hasB = true
				}
			}
			if hasA && hasB {
				return true
			}
		}
		return false
	}

	if !recorded("Go", m.Go) && !recorded("go", m.Go) {
		t.Errorf("docs/VERSIONS.md has no line that pins Go %s", m.Go)
	}
	if len(m.Require) == 0 || len(m.Tool) == 0 {
		t.Fatalf("go.mod has %d requires and %d tools; both lists must be set", len(m.Require), len(m.Tool))
	}
	for _, r := range m.Require {
		if !recorded(r.Path, r.Version) {
			t.Errorf("docs/VERSIONS.md does not record %s %s", r.Path, r.Version)
		}
	}
	for _, tl := range m.Tool {
		// The tool's version is the version of the module that provides it: the longest
		// required path that prefixes the tool path.
		best, ver := "", ""
		for _, r := range m.Require {
			if (tl.Path == r.Path || strings.HasPrefix(tl.Path, r.Path+"/")) && len(r.Path) > len(best) {
				best, ver = r.Path, r.Version
			}
		}
		if best == "" {
			t.Errorf("tool %s has no providing module in go.mod", tl.Path)
			continue
		}
		if !recorded(tl.Path, ver) {
			t.Errorf("docs/VERSIONS.md does not record tool %s %s", tl.Path, ver)
		}
	}
}

// No requirement may float: every version is an exact release or pseudo-version.
func TestF02_B_noFloatingVersionInGoMod(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "mod", "edit", "-json")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var m goMod
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	for _, r := range m.Require {
		if !strings.HasPrefix(r.Version, "v") || r.Version == "v0.0.0" {
			t.Errorf("%s has version %q, want an exact pinned version", r.Path, r.Version)
		}
	}
}
