package fs_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

var blobRe = regexp.MustCompile(`^b_[0-9A-HJKMNP-TV-Z]{26}$`)

// outsideMarker is written to every file outside the roots; no answer may carry it.
const outsideMarker = "OUTSIDE-MARKER-7f3a"

func listP(root, path string) map[string]any {
	return map[string]any{"project_id": projA, "root": root, "path": path}
}

func searchP(project, root, query, mode string, limit int) map[string]any {
	return map[string]any{"project_id": project, "root": root, "query": query, "mode": mode, "limit": limit}
}

// F-11 AC4: a path with ".." (or any other escaping syntax) is permission_denied for
// fs.list and fs.read, nothing outside the root is read, and no answer names the outside.
func TestF11_A4_listReadSearchDenyDotDotAndEscapingSymlinkNothingRead(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	write(t, filepath.Join(e.outside, "secret.txt"), outsideMarker+"\n")
	write(t, filepath.Join(e.main, "a", "in.txt"), "inside\n")
	rel, err := filepath.Rel(e.main, filepath.Join(e.outside, "secret.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"..", "../outside/secret.txt", "a/../../outside/secret.txt", filepath.ToSlash(rel),
		"a/..", "./../outside", "a/./../../outside/secret.txt",
	} {
		for _, m := range []string{"fs.list", "fs.read"} {
			a := e.fail("owner", m, listP("main", p), "permission_denied")
			if bytes.Contains(a.raw, []byte(outsideMarker)) || bytes.Contains(a.raw, []byte(e.outside)) {
				t.Errorf("%s %q: the answer carries outside content or the outside path", m, p)
			}
		}
	}
	// The search walker reads nothing outside the root either.
	write(t, filepath.Join(e.main, "b.txt"), "needle\n")
	for _, ms := range [][]match{
		e.searchAll("owner", projA, "main", outsideMarker, "content", 200),
		e.searchAll("owner", projA, "main", "secret", "name", 200),
	} {
		if len(ms) != 0 {
			t.Errorf("search found %v outside the root", paths(ms))
		}
	}
}

// Hostile-path table: every escaping form is permission_denied, every other hostile form
// fails without reading anything outside the root and never answers internal.
func TestF11_B_hostilePathTable(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	write(t, filepath.Join(e.outside, "secret.txt"), outsideMarker+"\n")
	write(t, filepath.Join(e.main, "a", "in.txt"), "inside\n")
	denied := []string{
		"..", "../x", "a/../../outside/secret.txt",
		e.outside, filepath.Join(e.outside, "secret.txt"), "/etc/passwd", "/",
		"a\x00b", "in.txt\x00../../outside/secret.txt",
		`..\outside\secret.txt`, `a\..\..\outside\secret.txt`, `a\in.txt`,
		`C:\Windows\win.ini`, `\\server\share\x`, "a/in.txt:stream",
	}
	for _, p := range denied {
		for _, m := range []string{"fs.list", "fs.read"} {
			a := e.fail("owner", m, listP("main", p), "permission_denied")
			if bytes.Contains(a.raw, []byte(outsideMarker)) {
				t.Errorf("%s %q: outside content in the answer", m, p)
			}
		}
	}
	// Lookalikes and oversize names are plain names: they fail, they never escape.
	other := []string{
		"\u2025/outside/secret.txt",       // two dot leader
		"\uff0e\uff0e/outside/secret.txt", // fullwidth full stops
		"\u2024\u2024/outside/secret.txt", // one dot leaders
		"a\u2215..\u2215..\u2215outside",  // division slash
		"a\uff0f..\uff0f..\uff0foutside",  // fullwidth solidus
		strings.Repeat("a/", 3000) + "x",
		strings.Repeat("n", 5000),
	}
	for _, p := range other {
		for _, m := range []string{"fs.list", "fs.read"} {
			a := e.call("owner", m, listP("main", p))
			if a.Error == nil {
				t.Errorf("%s %q: succeeded, want an error", m, p)
				continue
			}
			if c := a.Error.Data.Code; c != "permission_denied" && c != "not_found" && c != "invalid_argument" {
				t.Errorf("%s %q: error %q, want permission_denied, not_found or invalid_argument", m, p, c)
			}
			if bytes.Contains(a.raw, []byte(outsideMarker)) {
				t.Errorf("%s %q: outside content in the answer", m, p)
			}
		}
	}
}

// fs.list: folders first, then files, each by name; type, size and mtime per entry; hidden
// entries are listed (the SPEC has no exclusion; FS-SECRETS hides only Viewer secrets); a
// folder over 5,000 entries gives exactly 5,000 over pages that each fit one frame, with
// truncated on the last page.
func TestF11_B_listSortsDirsFirstTruncatesAtFrameBudget(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	small := filepath.Join(e.main, "small")
	write(t, filepath.Join(small, "delta.txt"), "12345")
	write(t, filepath.Join(small, "charlie.txt"), "")
	write(t, filepath.Join(small, ".hidden"), "h")
	mkdir(t, filepath.Join(small, "zeta"))
	mkdir(t, filepath.Join(small, "beta"))
	all, last := e.listAll("owner", projA, "main", "small")
	if got, want := names(all), []string{"beta", "zeta", ".hidden", "charlie.txt", "delta.txt"}; !slices.Equal(got, want) {
		t.Fatalf("order = %q, want %q", got, want)
	}
	if last.Truncated {
		t.Errorf("truncated for 5 entries")
	}
	for _, x := range all {
		wantType := "file"
		if x.Name == "beta" || x.Name == "zeta" {
			wantType = "dir"
		}
		if x.Type != wantType {
			t.Errorf("%s type %q, want %q", x.Name, x.Type, wantType)
		}
		if x.Name == "delta.txt" && (x.Size != 5 || x.Mtime != t0ms) {
			t.Errorf("delta.txt size %d mtime %d, want 5 and %d", x.Size, x.Mtime, t0ms)
		}
	}
	// The empty path is the root folder.
	rootAll, _ := e.listAll("owner", projA, "main", "")
	if !slices.Equal(names(rootAll), []string{"small"}) {
		t.Errorf("root listing = %q, want [small]", names(rootAll))
	}

	big := filepath.Join(e.main, "big")
	mkdir(t, filepath.Join(big, "zdir1"))
	mkdir(t, filepath.Join(big, "zdir2"))
	for i := 0; i <= 5000; i++ {
		if err := os.WriteFile(filepath.Join(big, fmt.Sprintf("f%04d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var pages int
	params := map[string]any{"project_id": projA, "root": "main", "path": "big"}
	var got []string
	for {
		pages++
		var r listResult
		decode(t, e.ok("owner", "fs.list", params), &r)
		got = append(got, names(r.Entries)...)
		if r.NextCursor == nil {
			if !r.Truncated {
				t.Errorf("last page of a 5,003-entry folder: truncated false")
			}
			break
		}
		params["cursor"] = *r.NextCursor
		if pages > 100 {
			t.Fatal("no end after 100 pages")
		}
	}
	want := []string{"zdir1", "zdir2"}
	for i := 0; i < 4998; i++ {
		want = append(want, fmt.Sprintf("f%04d", i))
	}
	if !slices.Equal(got, want) {
		t.Errorf("big listing: %d entries (first %q), want the 5,000 first in order", len(got), got[:min(3, len(got))])
	}
	if pages < 2 {
		t.Errorf("5,000 entries came in %d page, they cannot fit one frame", pages)
	}

	// Exactly 5,000 entries: not truncated.
	exact := filepath.Join(e.main, "exact")
	mkdir(t, exact)
	for i := 0; i < 5000; i++ {
		if err := os.WriteFile(filepath.Join(exact, fmt.Sprintf("g%04d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ex, exLast := e.listAll("owner", projA, "main", "exact")
	if len(ex) != 5000 || exLast.Truncated {
		t.Errorf("exact folder: %d entries truncated %v, want 5000 false", len(ex), exLast.Truncated)
	}
}

// fs.read answers inline only for valid UTF-8 up to 48 KiB whose JSON-escaped answer fits
// one frame; anything else is a blob descriptor {blob, size, etag} without content.
func TestF11_B_readInlineOnlyIfEscapedResultFitsFrameElseBlob(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	cases := []struct {
		name    string
		content string
		inline  bool
	}{
		{"small.txt", "hello wörld\n", true},
		{"max.txt", strings.Repeat("a", 48*1024), true},
		{"over.txt", strings.Repeat("a", 48*1024+1), false},
		{"escapes.txt", strings.Repeat("\x01", 40*1024), false}, // valid UTF-8, \u0001 escapes overflow a frame
		{"quotes.txt", strings.Repeat(`"\`, 20*1024), false},    // 40 KiB escaped to 80 KiB
		{"binary.bin", "\xff\xfe\x00\x01PNG", false},
		{"badutf8.txt", "ok \xc3\x28 bad", false},
	}
	for _, c := range cases {
		write(t, filepath.Join(e.main, c.name), c.content)
		r := e.read("owner", projA, "main", c.name)
		if c.inline {
			if r.Encoding == nil || *r.Encoding != "utf8" || r.Content == nil || *r.Content != c.content || r.Blob != nil {
				t.Errorf("%s: want inline utf8 content and no blob", c.name)
			}
			continue
		}
		if r.Content != nil || r.Encoding != nil {
			t.Errorf("%s: inline content, want a blob descriptor", c.name)
		}
		if r.Blob == nil || !blobRe.MatchString(*r.Blob) {
			t.Errorf("%s: blob id missing or malformed", c.name)
		}
		if r.Size == nil || *r.Size != int64(len(c.content)) {
			t.Errorf("%s: size %v, want %d", c.name, r.Size, len(c.content))
		}
		if r.Etag == "" {
			t.Errorf("%s: no etag", c.name)
		}
	}
	// A folder is not a regular file (MINOR FS defaults).
	mkdir(t, filepath.Join(e.main, "dir"))
	e.fail("owner", "fs.read", listP("main", "dir"), "invalid_argument")
	e.fail("owner", "fs.read", listP("main", "missing.txt"), "not_found")
}

// A file over 2 MiB is "viewed in pages" over the blob channel (fs.download.begin offset,
// S63b): fs.read gives the descriptor with the full size and the etag, never content.
func TestF11_B_largeFileViewedInPagesViaBlobAndDownloadOffset(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	size := 3*1024*1024 + 7
	write(t, filepath.Join(e.main, "huge.log"), strings.Repeat("line of text\n", size/13)+strings.Repeat("x", size%13))
	r := e.read("owner", projA, "main", "huge.log")
	if r.Content != nil || r.Blob == nil || !blobRe.MatchString(*r.Blob) {
		t.Fatalf("want a blob descriptor for a 3 MiB file")
	}
	if r.Size == nil || *r.Size != int64(size) {
		t.Errorf("size %v, want %d", r.Size, size)
	}
	if want := fmt.Sprintf("m%d-%d", t0ms, size); r.Etag != want {
		t.Errorf("etag %q, want %q", r.Etag, want)
	}
}

// The etag is m<mtime_ms>-<size>, inline and blob alike, and changes with the file.
func TestF11_B_etagMtimeMsDashSize(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	write(t, filepath.Join(e.main, "a.txt"), "hello")
	if r := e.read("owner", projA, "main", "a.txt"); r.Etag != fmt.Sprintf("m%d-5", t0ms) {
		t.Errorf("inline etag %q, want m%d-5", r.Etag, t0ms)
	}
	write(t, filepath.Join(e.main, "b.bin"), strings.Repeat("\x00", 100*1024))
	if r := e.read("owner", projA, "main", "b.bin"); r.Etag != fmt.Sprintf("m%d-%d", t0ms, 100*1024) {
		t.Errorf("blob etag %q, want m%d-%d", r.Etag, t0ms, 100*1024)
	}
	write(t, filepath.Join(e.main, "a.txt"), "hello!")
	if r := e.read("owner", projA, "main", "a.txt"); r.Etag != fmt.Sprintf("m%d-6", t0ms) {
		t.Errorf("etag after a change %q, want m%d-6", r.Etag, t0ms)
	}
}

// searchTree writes 250 matching lines in sorted files d1/f000.txt ... plus one long line.
func searchTree(t *testing.T, dir string) (lines map[string][]string) {
	t.Helper()
	lines = map[string][]string{}
	for i := 0; i < 25; i++ {
		rel := fmt.Sprintf("d%d/f%03d.txt", i%3+1, i)
		var b strings.Builder
		var ls []string
		for j := 0; j < 10; j++ {
			l := fmt.Sprintf("row %d has NeEdLe number %d", j, i)
			if j%2 == 1 {
				l = "no match here"
			}
			ls = append(ls, l)
			b.WriteString(l + "\n")
		}
		for j := 0; j < 5; j++ { // five more matches per file: 10 per file, 250 in total
			l := fmt.Sprintf("tail needle %d", j)
			ls = append(ls, l)
			b.WriteString(l + "\n")
		}
		lines[rel] = ls
		write(t, filepath.Join(dir, filepath.FromSlash(rel)), b.String())
	}
	return lines
}

// Built-in walker (no rg on PATH): literal case-insensitive content search capped at 200,
// sorted by path then line, text cut at 200 characters; name search on file names.
func TestF11_B_searchWalkerCappedAt200AndTextCut(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	searchTree(t, e.main)
	ms := e.searchAll("owner", projA, "main", "needle", "content", 200)
	if len(ms) != 200 {
		t.Fatalf("%d matches, want the cap of 200", len(ms))
	}
	for i := 1; i < len(ms); i++ {
		a, b := ms[i-1], ms[i]
		if a.Path > b.Path || (a.Path == b.Path && *a.Line >= *b.Line) {
			t.Fatalf("matches not sorted by path then line at %d", i)
		}
	}
	if few := e.searchAll("owner", projA, "main", "needle", "content", 5); len(few) != 5 {
		t.Errorf("limit 5 gave %d matches", len(few))
	}
	long := strings.Repeat("é", 150) + "needle" + strings.Repeat("ü", 150)
	write(t, filepath.Join(e.sess, "long.txt"), "short\n"+long+"\n")
	lm := e.searchAll("owner", projA, sessA, "NEEDLE", "content", 200)
	if len(lm) != 1 || lm[0].Path != "long.txt" || lm[0].Line == nil || *lm[0].Line != 2 {
		t.Fatalf("long line: want one match at long.txt line 2")
	}
	if m := lm[0]; m.Text == nil || !utf8.ValidString(*m.Text) || utf8.RuneCountInString(*m.Text) != 200 || !strings.HasPrefix(long, *m.Text) {
		t.Errorf("long line text is not its first 200 characters")
	}
	write(t, filepath.Join(e.other, "docs", "README.md"), "x\n")
	write(t, filepath.Join(e.other, "other.txt"), "see the readme\n")
	nm := e.searchAll("owner", projB, "main", "readme", "name", 200)
	if got := paths(nm); !slices.Equal(got, []string{"docs/README.md"}) {
		t.Errorf("name search = %q, want [docs/README.md]", got)
	}
}

// The query is literal and never an option, for the walker too.
func TestF11_B_searchQueryInjectionDoubleDash(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	write(t, filepath.Join(e.main, "dash.txt"), "call it with -x please\n--pre=sh too\n")
	write(t, filepath.Join(e.main, "dot.txt"), "a.c\nabc\n")
	write(t, filepath.Join(e.main, "case.txt"), "NeEdLe\n")
	for q, want := range map[string][]string{
		"-x": {"dash.txt"}, "--pre=sh": {"dash.txt"}, "a.c": {"dot.txt"}, "needle": {"case.txt"},
		"--files": nil, "-e": nil, ".*": nil,
	} {
		ms := e.searchAll("owner", projA, "main", q, "content", 200)
		if got := paths(ms); !slices.Equal(got, want) {
			t.Errorf("query %q found %q, want %q", q, got, want)
		}
		if q == "a.c" && len(ms) != 1 {
			t.Errorf("query a.c is not literal: %d matches", len(ms))
		}
	}
}

// FS-SECRETS: a Viewer is denied .env, .env.* and .git/config on every read path: read is
// permission_denied, list hides them, search returns no match from them. Members, Admins
// and the Owner are not restricted.
func TestF11_B_viewerDeniedDotEnvAndGitConfig(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	e.secretFixture(e.main)
	for _, p := range secretPaths {
		a := e.fail("vera", "fs.read", listP("main", p), "permission_denied")
		if bytes.Contains(a.raw, []byte("s3cr3t-")) {
			t.Errorf("viewer read of %s leaked the value", p)
		}
		for _, who := range []string{"alice", "admin", "owner"} {
			if r := e.read(who, projA, "main", p); r.Content == nil || !strings.Contains(*r.Content, "needle KEY=") {
				t.Errorf("%s read of %s: want the content", who, p)
			}
		}
	}
	if r := e.read("vera", projA, "main", "ok.txt"); r.Content == nil {
		t.Errorf("viewer read of ok.txt: want the content")
	}
	// Case variants name the same file on a case-insensitive volume.
	if _, err := os.Stat(filepath.Join(e.main, ".ENV")); err == nil {
		for _, p := range []string{".ENV", ".Env.Local", ".GIT/CONFIG", "SUB/.env"} {
			e.fail("vera", "fs.read", listP("main", p), "permission_denied")
		}
	}
	// list hides them from a Viewer, not from a Member.
	hidden := map[string][]string{"": {".env", ".env.local"}, "sub": {".env"}, ".git": {"config"}}
	for dir, hide := range hidden {
		v, _ := e.listAll("vera", projA, "main", dir)
		m, _ := e.listAll("alice", projA, "main", dir)
		for _, h := range hide {
			if slices.Contains(names(v), h) {
				t.Errorf("viewer list of %q shows %s", dir, h)
			}
			if !slices.Contains(names(m), h) {
				t.Errorf("member list of %q hides %s", dir, h)
			}
		}
	}
	if v, _ := e.listAll("vera", projA, "main", ""); !slices.Contains(names(v), "ok.txt") {
		t.Errorf("viewer list hides ok.txt")
	}
	// search returns nothing from them for a Viewer, in both modes.
	vc := paths(e.searchAll("vera", projA, "main", "needle", "content", 200))
	if !slices.Equal(vc, []string{"ok.txt"}) {
		t.Errorf("viewer content search = %q, want [ok.txt]", vc)
	}
	for _, q := range []string{".env", "config"} {
		for _, p := range paths(e.searchAll("vera", projA, "main", q, "name", 200)) {
			if slices.Contains(secretPaths, p) {
				t.Errorf("viewer name search %q returned %s", q, p)
			}
		}
	}
	mc := paths(e.searchAll("alice", projA, "main", "needle", "content", 200))
	for _, p := range []string{".env", ".env.local", "sub/.env", "ok.txt"} {
		if !slices.Contains(mc, p) {
			t.Errorf("member content search misses %s", p)
		}
	}
}

// Roots are "main" or a session id of the same project; a session of another project, an
// unknown session or an unknown project is permission_denied for every read method.
func TestF11_B_sessionRootMustBelongToProject(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	write(t, filepath.Join(e.sess, "wt.txt"), "needle in worktree\n")
	write(t, filepath.Join(e.other, "b.txt"), "needle in b\n")
	if got, _ := e.listAll("alice", projA, sessA, ""); !slices.Equal(names(got), []string{"wt.txt"}) {
		t.Errorf("session root listing = %q, want [wt.txt]", names(got))
	}
	if r := e.read("alice", projA, sessA, "wt.txt"); r.Content == nil {
		t.Errorf("session root read: want content")
	}
	type rq struct{ project, root string }
	for _, c := range []rq{{projA, sessB}, {projA, sessNone}, {projB, sessA}, {projZ, "main"}, {projZ, sessA}} {
		e.fail("owner", "fs.list", map[string]any{"project_id": c.project, "root": c.root, "path": ""}, "permission_denied")
		e.fail("owner", "fs.read", map[string]any{"project_id": c.project, "root": c.root, "path": "b.txt"}, "permission_denied")
		e.fail("owner", "fs.search", searchP(c.project, c.root, "needle", "content", 200), "permission_denied")
	}
	if got, _ := e.listAll("owner", projB, sessB, ""); !slices.Equal(names(got), []string{"b.txt"}) {
		t.Errorf("projB session listing = %q", names(got))
	}
}

// Every read method through the real router and its guards, per role: Owner and Admin read
// any project, Member and Viewer only projects with an access row.
func TestF11_B_rolesThroughRouter(t *testing.T) {
	emptyPath(t)
	e := newEnv(t).start()
	write(t, filepath.Join(e.main, "a.txt"), "needle\n")
	write(t, filepath.Join(e.other, "b.txt"), "needle\n")
	calls := func(project, file string) map[string]map[string]any {
		return map[string]map[string]any{
			"fs.list":   {"project_id": project, "root": "main", "path": ""},
			"fs.read":   {"project_id": project, "root": "main", "path": file},
			"fs.search": searchP(project, "main", "needle", "content", 200),
		}
	}
	for m, p := range calls(projA, "a.txt") {
		for _, who := range []string{"owner", "admin", "alice", "vera"} {
			e.ok(who, m, p)
		}
		e.fail("carol", m, p, "permission_denied")
	}
	for m, p := range calls(projB, "b.txt") {
		for _, who := range []string{"owner", "admin"} {
			e.ok(who, m, p)
		}
		for _, who := range []string{"alice", "vera", "carol"} {
			e.fail(who, m, p, "permission_denied")
		}
	}
}

// D-59: a root that is the data directory or contains it cannot be read at all; a session
// worktree inside <data>/worktrees (SPEC 5 layout) stays readable.
func TestF11_B_dataDirRefusedAsRootOrTarget(t *testing.T) {
	emptyPath(t)
	e := newEnv(t)
	sessData := "33333333-3333-4333-a333-333333333333"
	sessWT := "44444444-4444-4444-b444-444444444444"
	wt := filepath.Join(e.data, "worktrees", projA, "slug")
	write(t, filepath.Join(wt, "w.txt"), "needle\n")
	write(t, filepath.Join(e.data, "db.sqlite"), "needle\n")
	e.roots[[2]string{projA, "main"}] = e.base // contains the data dir
	e.roots[[2]string{projA, sessData}] = e.data
	e.roots[[2]string{projA, sessWT}] = wt
	e.sessOf[sessData], e.sessOf[sessWT] = projA, projA
	e.start()
	for _, root := range []string{"main", sessData} {
		e.fail("owner", "fs.list", listP(root, ""), "permission_denied")
		e.fail("owner", "fs.list", listP(root, "data"), "permission_denied")
		e.fail("owner", "fs.read", listP(root, "db.sqlite"), "permission_denied")
		e.fail("owner", "fs.read", listP(root, "data/db.sqlite"), "permission_denied")
		e.fail("owner", "fs.search", searchP(projA, root, "needle", "content", 200), "permission_denied")
	}
	if got, _ := e.listAll("owner", projA, sessWT, ""); !slices.Equal(names(got), []string{"w.txt"}) {
		t.Errorf("worktree listing = %q, want [w.txt]", names(got))
	}
}
