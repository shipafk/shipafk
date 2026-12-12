package main

import (
	"bytes"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Tests for F-02 slice S04 (PLAN.md): the validator moves to internal/jsonschema
// and this command becomes a thin main whose output and exit codes do not
// change. They run the command as a program, so they hold before and after the
// move. The slice has no numbered acceptance criterion, hence S04 in the names.

const s04Root = "../../.."

func s04Module(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s04Root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if m, ok := strings.CutPrefix(strings.TrimSpace(l), "module "); ok {
			return strings.TrimSpace(m)
		}
	}
	t.Fatal("go.mod has no module line")
	return ""
}

// s04Imports returns the import paths of every Go file of dir, by file name.
func s04Imports(t *testing.T, dir string, withTests bool) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no Go files in %s (%v)", dir, err)
	}
	out := map[string][]string{}
	for _, f := range files {
		if !withTests && strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range af.Imports {
			p, err := strconv.Unquote(im.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			out[filepath.Base(f)] = append(out[filepath.Base(f)], p)
		}
		if _, ok := out[filepath.Base(f)]; !ok {
			out[filepath.Base(f)] = nil
		}
	}
	return out
}

func s04Build(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "schema")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func s04Run(t *testing.T, bin, dir string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
	default:
		t.Fatal(err)
	}
	return so.String(), se.String(), code
}

// s04Tree is a copy of the real schemas and fixtures under dir/protocol.
func s04Tree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"schema", "fixtures"} {
		if err := os.CopyFS(filepath.Join(dir, "protocol", sub), os.DirFS(filepath.Join("..", "..", sub))); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestF02_S04_cli_realTreePassesSilently(t *testing.T) {
	bin := s04Build(t)
	stdout, stderr, code := s04Run(t, bin, s04Root, "--check-fixtures")
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q; want exit 0 and no output", code, stdout, stderr)
	}
}

func TestF02_S04_cli_badArgumentsPrintUsageAndExit2(t *testing.T) {
	bin := s04Build(t)
	for _, args := range [][]string{nil, {"--check"}, {"check-fixtures"}, {"--check-fixtures", "x"}} {
		stdout, stderr, code := s04Run(t, bin, s04Root, args...)
		if code != 2 || stdout != "" || stderr != "usage: schema --check-fixtures\n" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}
}

func TestF02_S04_cli_problemsAreListedOnStderrWithExit1(t *testing.T) {
	bin := s04Build(t)

	// Twin: the untouched copy passes, so a command that fails everything cannot pass below.
	if stdout, stderr, code := s04Run(t, bin, s04Tree(t), "--check-fixtures"); code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("clean copy: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	dup := s04Tree(t)
	if err := os.MkdirAll(filepath.Join(dup, "protocol", "fixtures", "invalid"), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dup, "protocol", "fixtures", "action.cancel.params.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dup, "protocol", "fixtures", "invalid", "action.cancel.params.dup.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}

	badSchema := s04Tree(t)
	if err := os.WriteFile(filepath.Join(badSchema, "protocol", "schema", "bad.json"), []byte(`{"nope":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ name, dir, want string }{
		{"an invalid fixture that validates", dup, "invalid/action.cancel.params.dup.json: invalid fixture validates against action.cancel.params\n"},
		{"a broken schema file", badSchema, "bad.json#: unknown member \"nope\"\n"},
	} {
		stdout, stderr, code := s04Run(t, bin, c.dir, "--check-fixtures")
		if code != 1 || stdout != "" || stderr != c.want {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit 1 and stderr %q", c.name, code, stdout, stderr, c.want)
		}
	}

	// No protocol/ directory at all: the open error names the directory.
	stdout, stderr, code := s04Run(t, bin, t.TempDir(), "--check-fixtures")
	if code != 1 || stdout != "" || !strings.HasPrefix(stderr, "open protocol/schema: ") || strings.Count(stderr, "\n") != 1 {
		t.Errorf("no protocol directory: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// An unreadable schema file is reported with its whole path, as before the move.
func TestF02_S04_cli_unreadableSchemaFileIsNamedByItsFullPath(t *testing.T) {
	bin := s04Build(t)
	dir := s04Tree(t)
	if err := os.Symlink(filepath.Join(dir, "gone.json"), filepath.Join(dir, "protocol", "schema", "zz.json")); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := s04Run(t, bin, dir, "--check-fixtures")
	want := "open " + filepath.Join("protocol", "schema", "zz.json") + ": no such file or directory\n"
	if code != 1 || stdout != "" || stderr != want {
		t.Errorf("exit %d, stdout %q, stderr %q; want exit 1 and stderr %q", code, stdout, stderr, want)
	}
}

func TestF02_S04_cli_isAThinMainOverInternalJsonschema(t *testing.T) {
	imps := s04Imports(t, ".", false)
	if len(imps) != 1 {
		var names []string
		for n := range imps {
			names = append(names, n)
		}
		slices.Sort(names)
		t.Fatalf("non-test files %v, want only main.go", names)
	}
	got, ok := imps["main.go"]
	if !ok {
		t.Fatal("main.go is missing")
	}
	if want := s04Module(t) + "/internal/jsonschema"; !slices.Contains(got, want) {
		t.Errorf("main.go imports %v, want %s among them", got, want)
	}
}

// The vectors generator is the independent oracle: it may use the brand
// constants it already uses, and nothing else of the module.
func TestF02_S04_vectorsOracleImportsNoProductionCode(t *testing.T) {
	mod := s04Module(t)
	for file, imps := range s04Imports(t, "../vectors", true) {
		for _, p := range imps {
			if (p == mod || strings.HasPrefix(p, mod+"/")) && p != mod+"/internal/brand" {
				t.Errorf("protocol/cmd/vectors/%s imports %s", file, p)
			}
		}
	}
}
