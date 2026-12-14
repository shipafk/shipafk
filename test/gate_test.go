//go:build integration

package test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/test/harness"
)

// S66a final tests (F-02 has no numbered AC for these; the rules are SPEC 3.3 dependencies,
// SPEC 8.3 no secret in any log, SPEC 9 no skipped test). The dependency allowlist and the
// handler coverage tests live in internal/daemon (deps_test.go, handlers_coverage_test.go).

func moduleRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// goFiles lists every Go file of the core module: nested modules (product/), testdata,
// vendor and VCS directories are not part of `go test ./...` and are left out.
func goFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "testdata", "vendor", "node_modules":
				return filepath.SkipDir
			}
			if path != root {
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func parseFile(t *testing.T, path string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return f
}

// ---- no depspin ----

// The temporary pin package is gone, nothing imports it and the pin doc no longer
// describes it; every package it blank-imported has a real importer, so `go mod tidy`
// drops no pinned module.
func TestB_depspinIsRemoved(t *testing.T) {
	root := moduleRoot(t)
	if _, err := os.Stat(filepath.Join(root, "internal", "depspin")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("internal/depspin still exists (stat error %v): S66a deletes it", err)
	}
	doc, err := os.ReadFile(filepath.Join(root, "docs", "VERSIONS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(doc), "depspin") {
		t.Error("docs/VERSIONS.md still mentions the temporary pin package")
	}
	for _, p := range goFiles(t, root) {
		for _, imp := range parseFile(t, p).Imports {
			if strings.HasSuffix(strings.Trim(imp.Path.Value, `"`), "/internal/depspin") {
				t.Errorf("%s imports internal/depspin", p)
			}
		}
	}
}

func TestB_everyPackageDepspinPinnedHasARealImporter(t *testing.T) {
	root := moduleRoot(t)
	cmd := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`, "./...")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0", "GOPROXY=off")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	pinned := []string{
		"github.com/coder/websocket", "github.com/creack/pty", "github.com/flynn/noise",
		"golang.org/x/crypto/acme/autocert", "golang.org/x/crypto/chacha20poly1305",
		"modernc.org/sqlite", "rsc.io/qr",
	}
	importers := map[string][]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasSuffix(f[0], "/internal/depspin") {
			continue
		}
		for _, imp := range f[1:] {
			importers[imp] = append(importers[imp], f[0])
		}
	}
	for _, p := range pinned {
		if len(importers[p]) == 0 {
			t.Errorf("%s has no importer besides depspin: go mod tidy would drop a pinned module (stop and report)", p)
		}
	}
}

// ---- zero skipped tests ----

// tagsOf lists the tags a build constraint mentions.
func tagsOf(x constraint.Expr) []string {
	switch e := x.(type) {
	case *constraint.TagExpr:
		return []string{e.Tag}
	case *constraint.NotExpr:
		return tagsOf(e.X)
	case *constraint.AndExpr:
		return append(tagsOf(e.X), tagsOf(e.Y)...)
	case *constraint.OrExpr:
		return append(tagsOf(e.X), tagsOf(e.Y)...)
	}
	return nil
}

// satisfiableWithout reports whether some setting of the other tags satisfies x while the
// tag off is not set: false means the file builds only when someone passes -tags=off.
func satisfiableWithout(x constraint.Expr, off string) bool {
	var tags []string
	for _, tg := range tagsOf(x) {
		if tg != off && !slices.Contains(tags, tg) {
			tags = append(tags, tg)
		}
	}
	for set := 0; set < 1<<len(tags); set++ {
		if x.Eval(func(tag string) bool {
			i := slices.Index(tags, tag)
			return i >= 0 && set&(1<<i) != 0
		}) {
			return true
		}
	}
	return false
}

// skipFindings reports, one line per finding, what in a Go source file can skip a test:
// a Skip, Skipf or SkipNow selector, a testing.Short call, and (test files only) a build
// constraint that disables the file whatever the other tags are. It looks at the syntax
// tree, so text in strings and comments is not a finding. It reads only files that are
// test files or import "testing".
func skipFindings(name string, src []byte) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return []string{name + ": cannot parse: " + err.Error()}
	}
	isTest := strings.HasSuffix(name, "_test.go")
	importsTesting := false
	for _, imp := range f.Imports {
		if imp.Path.Value == `"testing"` {
			importsTesting = true
		}
	}
	if !isTest && !importsTesting {
		return nil
	}
	var out []string
	add := func(pos token.Pos, what string) {
		out = append(out, fmt.Sprintf("%s:%d: %s", name, fset.Position(pos).Line, what))
	}
	if isTest {
		for _, cg := range f.Comments {
			if cg.Pos() >= f.Package {
				break
			}
			for _, c := range cg.List {
				if !constraint.IsGoBuild(c.Text) && !constraint.IsPlusBuild(c.Text) {
					continue
				}
				x, err := constraint.Parse(c.Text)
				switch {
				case err != nil:
					add(c.Pos(), "unparsable build constraint")
				case !satisfiableWithout(x, "ignore"):
					add(c.Pos(), "build constraint disables the test file (ignore tag)")
				}
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "Skip", "Skipf", "SkipNow":
			add(sel.Pos(), "test skip ("+sel.Sel.Name+")")
		case "Short":
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "testing" {
				add(sel.Pos(), "testing.Short branch")
			}
		}
		return true
	})
	return out
}

func TestB_zeroSkippedTests(t *testing.T) {
	root := moduleRoot(t)
	files := goFiles(t, root)
	tests := 0
	var found []string
	for _, p := range files {
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, p)
		if strings.HasSuffix(p, "_test.go") {
			tests++
		}
		found = append(found, skipFindings(filepath.ToSlash(rel), src)...)
	}
	if tests < 100 || !slices.ContainsFunc(files, func(p string) bool { return strings.HasSuffix(filepath.ToSlash(p), "test/gate_test.go") }) {
		t.Fatalf("the scan saw only %d test files and not this one: the walk is broken", tests)
	}
	if len(found) != 0 {
		t.Errorf("%d skipped or disabled tests (SPEC 9: no skipped tests):\n  %s", len(found), strings.Join(found, "\n  "))
	}
}

// The scan must flag each way a test can be skipped or disabled, and pass ordinary code.
func TestB_zeroSkippedScanFlagsEachForm(t *testing.T) {
	const head = "package p\n\nimport \"testing\"\n\n"
	cases := []struct {
		name, src string
		want      string // "" means no finding
	}{
		{"x_test.go", head + "func TestA(t *testing.T) { t.Skip(\"no\") }\n", "test skip (Skip)"},
		{"x_test.go", head + "func TestA(t *testing.T) { t.Skipf(\"no %d\", 1) }\n", "test skip (Skipf)"},
		{"x_test.go", head + "func TestA(t *testing.T) { t.SkipNow() }\n", "test skip (SkipNow)"},
		{"x_test.go", head + "func BenchmarkA(b *testing.B) { b.Skip() }\n", "test skip (Skip)"},
		{"x_test.go", head + "func helper(tb testing.TB) { tb.SkipNow() }\n", "test skip (SkipNow)"},
		{"x_test.go", head + "func TestA(t *testing.T) { if testing.Short() { return } }\n", "testing.Short branch"},
		{"helpers.go", head + "func Need(t testing.TB) { t.Skip(\"no tool\") }\n", "test skip (Skip)"}, // a non-test file that imports testing
		{"x_test.go", "//go:build ignore\n\n" + head, "disables the test file"},
		{"x_test.go", "// +build ignore\n\n" + head, "disables the test file"},
		{"x_test.go", "//go:build ignore && linux\n\n" + head, "disables the test file"},
		// Ordinary code that must pass.
		{"x_test.go", head + "func TestA(t *testing.T) { t.Run(\"skip nothing\", func(t *testing.T) {}); _ = \"t.Skip(x)\" } // t.Skip is not called\n", ""},
		{"x_test.go", "//go:build !ignore\n\n" + head, ""},
		{"x_test.go", "//go:build integration\n\n" + head, ""},
		{"x_test.go", "//go:build linux || darwin\n\n" + head, ""},
		{"x_test.go", "//go:build !windows && !plan9\n\n" + head, ""},
		{"x_test.go", "//go:build ignore || linux\n\n" + head, ""},
		{"x_test.go", head + "type s struct{}\n\nfunc (s) Skipper() {}\n\nfunc TestA(t *testing.T) { s{}.Skipper(); skip := true; _ = skip }\n", ""},
		{"gen.go", "//go:build ignore\n\npackage main\n\nfunc main() { var p struct{ Skip func() }; p.Skip() }\n", ""}, // a generator: not a test, no testing import
	}
	for i, c := range cases {
		got := strings.Join(skipFindings(c.name, []byte(c.src)), "\n")
		switch {
		case c.want == "" && got != "":
			t.Errorf("case %d: unexpected finding %q", i, got)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("case %d: findings %q lack %q", i, got, c.want)
		}
	}
	if got := skipFindings("x_test.go", []byte("package p\nfunc (")); len(got) == 0 {
		t.Error("a file that does not parse must be a finding, not silently skipped")
	}
}

// ---- the gate runs every test through the skip filter ----

// gateLines are the recipe lines of the Makefile gate target.
func gateLines(t *testing.T, root string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	in := false
	for _, l := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(l, "gate:"):
			in = true
		case in && strings.HasPrefix(l, "\t"):
			out = append(out, strings.TrimSpace(l))
		case in && l != "":
			in = false
		}
	}
	return out
}

// isSkipCheckLine: the unit-test line run with -json and piped into the noskip program.
func isSkipCheckLine(l string) bool {
	pipe := strings.Index(l, "|")
	prog := strings.Index(l, "tools/noskip")
	if pipe < 0 || prog < pipe || strings.Contains(l, "-tags=") {
		return false
	}
	run := l[:pipe]
	for _, m := range []string{"go test", "-race", "-count=1", "-json", "./..."} {
		if !strings.Contains(run, m) {
			return false
		}
	}
	return true
}

func TestB_makefileGateAndCIRunTheTestsThroughTheSkipCheck(t *testing.T) {
	root := moduleRoot(t)
	if !slices.ContainsFunc(gateLines(t, root), isSkipCheckLine) {
		t.Errorf("the Makefile gate target has no `go test -race -count=1 -json ./... | go run ./tools/noskip` line: %q", gateLines(t, root))
	}
	ci, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(ci), "\n") {
		lines = append(lines, strings.TrimPrefix(strings.TrimSpace(l), "run: "))
	}
	if !slices.ContainsFunc(lines, isSkipCheckLine) {
		t.Error("ci.yml has no step that pipes `go test -race -count=1 -json ./...` into tools/noskip, identical to the Makefile line")
	}
	// The check line is a pure function of the text: reject the near misses.
	for _, l := range []string{
		"go test -race -count=1 ./...",
		"go test -race -count=1 -json ./...",
		"go test -race -count=1 -json ./... | cat",
		"go run ./tools/noskip | go test -race -count=1 -json ./...",
		"go test -race -count=1 -json -tags=integration ./test/... | go run ./tools/noskip",
		"go test -count=1 -json ./... | go run ./tools/noskip",
	} {
		if isSkipCheckLine(l) {
			t.Errorf("isSkipCheckLine accepts %q", l)
		}
	}
	if !isSkipCheckLine("go test -race -count=1 -json ./... | go run ./tools/noskip") {
		t.Error("isSkipCheckLine rejects the intended line")
	}
}

// ev renders one line of the `go test -json` stream.
func ev(action, pkg, test, output string) string {
	b, _ := json.Marshal(struct {
		Action, Package string
		Test            string `json:",omitempty"`
		Output          string `json:",omitempty"`
	}{action, pkg, test, output})
	return string(b) + "\n"
}

func buildNoskip(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "noskip")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, "./tools/noskip")
	cmd.Dir = moduleRoot(t)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./tools/noskip: %v\n%s", err, out)
	}
	return bin
}

func runNoskip(t *testing.T, bin, stream string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Stdin = strings.NewReader(stream)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
	default:
		t.Fatalf("run noskip: %v", err)
	}
	return so.String(), se.String(), code
}

// tools/noskip reads a `go test -json` stream, prints the test output as `go test` would
// have printed it, and exits nonzero on a skipped test (an event with Action skip that
// names a Test; the package-level skip of "[no test files]" is not a skipped test), on any
// failed test or package (so the pipeline cannot hide a failure when the shell has no
// pipefail), and on an empty stream (nothing ran).
func TestB_noskipFilterContract(t *testing.T) {
	bin := buildNoskip(t)
	passing := ev("start", "p", "", "") +
		ev("run", "p", "TestA", "") +
		ev("output", "p", "TestA", "=== RUN   TestA\n") +
		ev("output", "p", "TestA", "--- PASS: TestA (0.00s)\n") +
		ev("pass", "p", "TestA", "") +
		ev("output", "p", "", "PASS\n") +
		ev("output", "p", "", "ok  \tp\t0.01s\n") +
		ev("pass", "p", "", "") +
		ev("start", "q", "", "") +
		ev("output", "q", "", "?   \tq\t[no test files]\n") +
		ev("skip", "q", "", "") // a package without tests is reported as a package-level skip

	t.Run("passing run with a package without tests", func(t *testing.T) {
		so, se, code := runNoskip(t, bin, passing)
		if code != 0 {
			t.Fatalf("exit %d on a run without skipped tests; stderr: %s", code, se)
		}
		for _, want := range []string{"=== RUN   TestA\n--- PASS: TestA (0.00s)\n", "ok  \tp\t0.01s\n", "q\t[no test files]\n"} {
			if !strings.Contains(so, want) {
				t.Errorf("stdout lacks the test output %q; got %q", want, so)
			}
		}
		if strings.Contains(so, `"Action"`) {
			t.Errorf("stdout is the raw JSON stream, not readable output: %q", so)
		}
	})

	t.Run("a skipped test fails the run and is named", func(t *testing.T) {
		stream := passing +
			ev("start", "r", "", "") +
			ev("run", "r", "TestSkipped", "") +
			ev("output", "r", "TestSkipped", "--- SKIP: TestSkipped (0.00s)\n") +
			ev("skip", "r", "TestSkipped", "") +
			ev("output", "r", "", "ok  \tr\t0.01s\n") +
			ev("pass", "r", "", "")
		so, se, code := runNoskip(t, bin, stream)
		if code == 0 {
			t.Fatal("exit 0 although a test was skipped")
		}
		if !strings.Contains(se, "TestSkipped") || !strings.Contains(strings.ToLower(se), "skip") {
			t.Errorf("stderr does not name the skipped test: %q", se)
		}
		if !strings.Contains(so, "ok  \tr\t0.01s\n") || !strings.Contains(so, "ok  \tp\t0.01s\n") {
			t.Errorf("the output before and after the skip was not printed: %q", so)
		}
	})

	t.Run("a failed test fails the run", func(t *testing.T) {
		stream := ev("run", "p", "TestB", "") + ev("output", "p", "TestB", "--- FAIL: TestB (0.00s)\n") + ev("fail", "p", "TestB", "") + ev("fail", "p", "", "")
		if _, _, code := runNoskip(t, bin, stream); code == 0 {
			t.Error("exit 0 although a test failed")
		}
	})

	t.Run("a failed package without a test event fails the run", func(t *testing.T) {
		stream := ev("start", "p", "", "") + ev("output", "p", "", "FAIL\tp [build failed]\n") + ev("fail", "p", "", "")
		if _, _, code := runNoskip(t, bin, stream); code == 0 {
			t.Error("exit 0 although a package failed")
		}
	})

	t.Run("an empty stream fails the run", func(t *testing.T) {
		if _, _, code := runNoskip(t, bin, ""); code == 0 {
			t.Error("exit 0 although no test event arrived")
		}
	})
}

// ---- SPEC 8.3 fixture secret scan ----

type recorder struct{ msgs []string }

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
}

// selectors returns every selector name (x.Name) in the file, or only inside the function
// fn when fn is not empty.
func selectors(t *testing.T, path, fn string) map[string]bool {
	t.Helper()
	f := parseFile(t, path)
	out := map[string]bool{}
	visit := func(n ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok {
				out[s.Sel.Name] = true
			}
			return true
		})
	}
	if fn == "" {
		visit(f)
		return out
	}
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == fn && fd.Body != nil {
			visit(fd.Body)
		}
	}
	return out
}

// The scan helpers must catch a planted fixture secret (negative control) in the daemon
// log file, a rotated one and the captured log, name the label and never the value, and
// stay quiet on a clean log; and the daemon-level rigs must call them.
func TestB_fixtureSecretLogScanAcrossTestRuns(t *testing.T) {
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, t.TempDir())
	if err := os.MkdirAll(l.Logs, 0o700); err != nil {
		t.Fatal(err)
	}
	secrets := testkit.NewSecrets()
	rig := &harness.Rig{Layout: l, Secrets: secrets, Logs: secrets.NewCapture()} // the capture exists before the secret
	token := secrets.New(t, "planted token")
	hexToken := fmt.Sprintf("%x", token)

	scan := func() string {
		rec := &recorder{}
		rig.ScanSecrets(rec)
		return strings.Join(rec.msgs, "\n")
	}
	if got := scan(); got != "" {
		t.Fatalf("a clean log reported: %s", got)
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ name, path, text, where string }{
		{"active log file", l.Log, "level=INFO msg=boot token=" + token + "\n", "daemon log"},
		{"rotated log file", l.Log + ".1", "level=DEBUG msg=old token=" + token + "\n", "daemon log"},
		{"hex form in the log file", l.Log, "level=INFO msg=dump " + hexToken + "\n", "daemon log"},
	} {
		write(c.path, c.text)
		got := scan()
		if !strings.Contains(got, c.where) || !strings.Contains(got, "planted token") {
			t.Errorf("%s: the scan did not report the planted secret: %q", c.name, got)
		}
		if strings.Contains(got, token) || strings.Contains(got, hexToken) {
			t.Errorf("%s: the report carries the secret value", c.name)
		}
		if err := os.Remove(c.path); err != nil {
			t.Fatal(err)
		}
		if got := scan(); got != "" {
			t.Fatalf("%s: the scan still reports after the file is gone: %q", c.name, got)
		}
	}
	rig.Logs.Logger().Info("handled request", "token", token)
	got := scan()
	if !strings.Contains(got, "captured log") || !strings.Contains(got, "planted token") || strings.Contains(got, token) {
		t.Errorf("the captured log scan missed the planted secret or printed it: %q", got)
	}

	// The rigs call the scan: the harness at teardown, every daemon test rig that registers secrets.
	root := moduleRoot(t)
	rigFile := filepath.Join(root, "test", "harness", "rig.go")
	for fn, want := range map[string][]string{
		"Start":       {"Cleanup", "Stop"},
		"Stop":        {"ScanSecrets"},
		"ScanSecrets": {"AssertAbsent", "AssertNoSecrets"},
	} {
		got := selectors(t, rigFile, fn)
		for _, w := range want {
			if !got[w] {
				t.Errorf("test/harness/rig.go: %s does not use %s, so a daemon log is not scanned at teardown", fn, w)
			}
		}
	}
	files, err := filepath.Glob(filepath.Join(root, "internal", "daemon", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	// The daemon tests scan the daemon's own log file (Layout.Log) for the registered
	// secrets after the daemon stopped; rigs that only reuse a registry rely on those.
	scanners := 0
	for _, p := range files {
		if sel := selectors(t, p, ""); sel["AssertAbsent"] && sel["Log"] {
			scanners++
		}
	}
	if scanners < 2 {
		t.Errorf("%d internal/daemon test files scan the daemon log file for fixture secrets, want at least 2", scanners)
	}
}
