//go:build !windows

package fs_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

func symlink(t *testing.T, target, link string) {
	t.Helper()
	mkdir(t, filepath.Dir(link))
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
}

// F-11 AC4, symlink half: a symlink leading outside the root (directly, in the middle of
// the path, through a chain) is permission_denied for list and read, nothing outside is
// read, and neither search engine follows it out of the root.
func TestF11_A4_symlinkEscapesDeniedNothingRead(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	write(t, filepath.Join(e.outside, "secret.txt"), outsideMarker+"\n")
	write(t, filepath.Join(e.main, "in", "ok.txt"), "inside\n")
	symlink(t, filepath.Join(e.outside, "secret.txt"), filepath.Join(e.main, "toFile"))
	symlink(t, e.outside, filepath.Join(e.main, "toDir"))
	symlink(t, "../outside", filepath.Join(e.main, "relDir"))
	symlink(t, filepath.Join(e.main, "hop2"), filepath.Join(e.main, "hop1")) // chain: hop1 -> hop2 -> outside
	symlink(t, e.outside, filepath.Join(e.main, "hop2"))
	symlink(t, filepath.Join(e.main, "loopB"), filepath.Join(e.main, "loopA"))
	symlink(t, filepath.Join(e.main, "loopA"), filepath.Join(e.main, "loopB"))
	symlink(t, "/", filepath.Join(e.main, "slash"))
	for _, p := range []string{
		"toFile", "toDir/secret.txt", "relDir/secret.txt", "hop1/secret.txt", "in/../toDir/secret.txt",
		"slash/etc/passwd",
	} {
		a := e.fail("owner", "fs.read", listP("main", p), "permission_denied")
		if bytes.Contains(a.raw, []byte(outsideMarker)) || bytes.Contains(a.raw, []byte(e.outside)) {
			t.Errorf("read %q: answer carries outside content or path", p)
		}
	}
	for _, p := range []string{"toDir", "relDir", "hop1", "slash"} {
		e.fail("owner", "fs.list", listP("main", p), "permission_denied")
	}
	for _, p := range []string{"loopA", "loopA/x"} {
		for _, m := range []string{"fs.read", "fs.list"} {
			a := e.call("owner", m, listP("main", p))
			if a.Error == nil || a.Error.Data.Code == "internal" {
				t.Errorf("%s %q (symlink loop): want a refusal, got %v", m, p, a.Error)
			}
		}
	}
	// A symlink in the middle of the path that stays inside the root reads.
	// The link target is relative: the S20 confine package refuses every absolute symlink, even
	// one that points inside the root (its own test pins that), so only relative ones can be followed.
	symlink(t, "in", filepath.Join(e.main, "alias"))
	if r := e.read("owner", projA, "main", "alias/ok.txt"); r.Content == nil || *r.Content != "inside\n" {
		t.Errorf("inside symlink in the middle: want the content")
	}
	// The listing shows a symlink as a symlink, without following it.
	all, _ := e.listAll("owner", projA, "main", "")
	for _, x := range all {
		if x.Name == "toDir" && x.Type != "symlink" {
			t.Errorf("toDir listed as %q, want symlink", x.Type)
		}
	}
	// The walker never follows a symlink out of the root.
	if ms := e.searchAll("owner", projA, "main", outsideMarker, "content", 200); len(ms) != 0 {
		t.Errorf("walker content search followed a symlink out: %q", paths(ms))
	}
	if ms := e.searchAll("owner", projA, "main", "secret", "name", 200); len(ms) != 0 {
		t.Errorf("walker name search followed a symlink out: %q", paths(ms))
	}
}

// FS-SECRETS by file identity: a symlink alias of .env or of .git is denied to a Viewer.
func TestF11_B_viewerDeniedSecretsThroughSymlinkAlias(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	e.secretFixture(e.main)
	symlink(t, ".env", filepath.Join(e.main, "innocent.txt"))
	symlink(t, ".git", filepath.Join(e.main, "g"))
	for _, p := range []string{"innocent.txt", "g/config"} {
		e.fail("vera", "fs.read", listP("main", p), "permission_denied")
		if r := e.read("alice", projA, "main", p); r.Content == nil {
			t.Errorf("member read of %s: want the content", p)
		}
	}
}

// D-59 through a symlinked alias: a root given as a symlink to the data directory is refused.
func TestF11_B_dataDirRefusedThroughSymlinkedRoot(t *testing.T) {
	emptyPath(t)
	e := newEnv(t)
	alias := filepath.Join(e.base, "alias")
	symlink(t, e.data, alias)
	write(t, filepath.Join(e.data, "db.sqlite"), "needle\n")
	e.roots[[2]string{projA, "main"}] = alias
	e.start()
	e.fail("owner", "fs.list", listP("main", ""), "permission_denied")
	e.fail("owner", "fs.read", listP("main", "db.sqlite"), "permission_denied")
	e.fail("owner", "fs.search", searchP(projA, "main", "needle", "content", 200), "permission_denied")
}

// rgStub is a PATH stub for rg: it records its arguments (one per line), its physical
// working directory and whether standard input had data, then prints the canned rg --json
// output. It refuses to run without --json.
type rgStub struct {
	dir, log string
}

func newRgStub(t *testing.T, canned string, exit int) *rgStub {
	t.Helper()
	s := &rgStub{dir: t.TempDir(), log: filepath.Join(t.TempDir(), "rg")}
	out := s.log + ".out"
	if err := os.WriteFile(out, []byte(canned), 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
: > '%[1]s.args'
for a in "$@"; do printf '%%s\n' "$a" >> '%[1]s.args'; done
pwd -P > '%[1]s.cwd'
if IFS= read -r line; then echo open > '%[1]s.stdin'; else echo closed > '%[1]s.stdin'; fi
case " $* " in *" --json "*) ;; *) echo "fake rg: only --json output" >&2; exit 2;; esac
/bin/cat '%[2]s'
exit %[3]d
`, s.log, out, exit)
	if err := os.WriteFile(filepath.Join(s.dir, "rg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", s.dir)
	return s
}

func (s *rgStub) args(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(s.log + ".args")
	if err != nil {
		t.Fatalf("rg was not run: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func (s *rgStub) file(t *testing.T, ext string) string {
	t.Helper()
	b, err := os.ReadFile(s.log + ext)
	if err != nil {
		t.Fatalf("rg stub %s: %v", ext, err)
	}
	return strings.TrimSpace(string(b))
}

// rgJSON renders matches the way rg --json prints them for a search of ".", files sorted by
// path, lines in order: begin, match..., end per file, then summary.
func rgJSON(t *testing.T, lines map[string][]string, query string) string {
	t.Helper()
	var files []string
	for f := range lines {
		files = append(files, f)
	}
	sort.Strings(files)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	text := func(s string) map[string]string { return map[string]string{"text": s} }
	for _, f := range files {
		p := text("./" + f)
		_ = enc.Encode(map[string]any{"type": "begin", "data": map[string]any{"path": p}})
		for i, l := range lines[f] {
			at := strings.Index(strings.ToLower(l), strings.ToLower(query))
			if at < 0 {
				continue
			}
			_ = enc.Encode(map[string]any{"type": "match", "data": map[string]any{
				"path": p, "lines": text(l + "\n"), "line_number": i + 1, "absolute_offset": 0,
				"submatches": []any{map[string]any{"match": text(l[at : at+len(query)]), "start": at, "end": at + len(query)}},
			}})
		}
		_ = enc.Encode(map[string]any{"type": "end", "data": map[string]any{"path": p, "binary_offset": nil}})
	}
	_ = enc.Encode(map[string]any{"type": "summary", "data": map[string]any{}})
	return b.String()
}

// checkRgArgs: the query follows "--"; --json, --no-config, --no-follow, fixed strings and
// ignore case are given; nothing follows symlinks, reads archives or runs a preprocessor.
func checkRgArgs(t *testing.T, args []string, query string) {
	t.Helper()
	dd := slices.Index(args, "--")
	if dd < 0 || dd+1 >= len(args) || args[dd+1] != query {
		t.Fatalf("rg args %q: the query does not follow --", args)
	}
	opts := args[:dd]
	for _, want := range [][]string{{"--json"}, {"--no-config"}, {"--no-follow"}, {"-F", "--fixed-strings"}, {"-i", "--ignore-case"}} {
		if !slices.ContainsFunc(opts, func(a string) bool { return slices.Contains(want, a) }) {
			t.Errorf("rg options %q lack %q", opts, want)
		}
	}
	for _, a := range opts {
		if a == query || a == "-L" || a == "--follow" || a == "-z" || a == "--search-zip" || strings.HasPrefix(a, "--pre") {
			t.Errorf("rg option %q is not allowed", a)
		}
	}
}

// rg (PATH stub) and the built-in walker give the same 200 capped results for the same
// tree; rg runs in the resolved root with stdin closed and safe options.
func TestF11_B_searchRgStubAndWalkerAgreeCappedAt200(t *testing.T) {
	emptyPath(t)
	ew := newEnv(t).start()
	lines := searchTree(t, ew.main)
	walker := ew.searchAll("owner", projA, "main", "needle", "content", 200)

	stub := newRgStub(t, rgJSON(t, lines, "needle"), 0)
	er := newEnv(t).start()
	searchTree(t, er.main)
	viaRg := er.searchAll("owner", projA, "main", "needle", "content", 200)
	checkRgArgs(t, stub.args(t), "needle")
	if got := stub.file(t, ".cwd"); got != er.main {
		t.Errorf("rg ran in another folder than the resolved root")
	}
	if got := stub.file(t, ".stdin"); got != "closed" {
		t.Errorf("rg stdin had data")
	}
	if len(walker) != 200 || len(viaRg) != 200 {
		t.Fatalf("walker %d, rg %d matches, want 200 each", len(walker), len(viaRg))
	}
	wj, _ := json.Marshal(walker)
	rj, _ := json.Marshal(viaRg)
	if !bytes.Equal(wj, rj) {
		t.Errorf("rg and walker results differ")
	}
}

// The query is passed after "--", so a query beginning with "-" is never an rg option.
func TestF11_B_searchQueryInjectionDoubleDashRg(t *testing.T) {
	for _, q := range []string{"--pre=sh", "-e", "--files", "-L", "--search-zip"} {
		stub := newRgStub(t, rgJSON(t, nil, q), 1)
		e := newEnv(t).start()
		write(t, filepath.Join(e.main, "a.txt"), "nothing\n")
		if ms := e.searchAll("owner", projA, "main", q, "content", 200); len(ms) != 0 {
			t.Errorf("query %q: %d matches from empty rg output", q, len(ms))
		}
		checkRgArgs(t, stub.args(t), q)
	}
}

// FS-SECRETS on the rg engine: rg output from .env, .env.* and .git/config never reaches a
// Viewer.
func TestF11_B_viewerDeniedDotEnvAndGitConfigRg(t *testing.T) {
	lines := map[string][]string{}
	for _, p := range append(slices.Clone(secretPaths), "ok.txt") {
		lines[p] = []string{"needle here"}
	}
	newRgStub(t, rgJSON(t, lines, "needle"), 0)
	e := newEnv(t).start()
	e.secretFixture(e.main)
	if got := paths(e.searchAll("vera", projA, "main", "needle", "content", 200)); !slices.Equal(got, []string{"ok.txt"}) {
		t.Errorf("viewer rg search = %q, want [ok.txt]", got)
	}
	mc := paths(e.searchAll("alice", projA, "main", "needle", "content", 200))
	for _, p := range []string{".env", "ok.txt"} {
		if !slices.Contains(mc, p) {
			t.Errorf("member rg search misses %s", p)
		}
	}
}
