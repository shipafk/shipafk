package confine_test

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/testkit"
)

// tree is a project root next to an outside directory, both under one t.TempDir:
//
//	base/root/a/inner.txt   "inner"
//	base/root/b.txt         "bee"
//	base/<outsideName>/secret.txt   a registered fixture secret
type tree struct {
	base, root, outside string
	outsideName         string
	secret              string
	secrets             *testkit.Secrets
}

func newTree(t *testing.T) tree {
	t.Helper()
	tr := tree{base: t.TempDir(), secrets: testkit.NewSecrets()}
	tr.root = filepath.Join(tr.base, "root")
	tr.outsideName = "outside-" + strings.ToLower(rand.Text()[:12])
	tr.outside = filepath.Join(tr.base, tr.outsideName)
	tr.secret = tr.secrets.New(t, "outside file content")
	mkdir(t, filepath.Join(tr.root, "a"))
	mkdir(t, tr.outside)
	write(t, filepath.Join(tr.root, "a", "inner.txt"), "inner")
	write(t, filepath.Join(tr.root, "b.txt"), "bee")
	write(t, filepath.Join(tr.outside, "secret.txt"), tr.secret)
	return tr
}

func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
}

func openRoot(t *testing.T, dir string) *confine.Root {
	t.Helper()
	r, err := confine.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// readVia opens name through r, reads it to the end and closes it.
func readVia(t *testing.T, r *confine.Root, name string) string {
	t.Helper()
	f, err := r.Open(name)
	if err != nil {
		t.Fatalf("Open %q: unexpected error: %v", name, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("Open %q: read: %v", name, err)
	}
	return string(b)
}

// assertDeniedNoLeak checks that a call was refused with ErrDenied, returned no
// open file, and that the error text names neither the outside directory nor
// carries the outside file's content.
func assertDeniedNoLeak(t *testing.T, tr tree, what string, f *os.File, err error) {
	t.Helper()
	if f != nil {
		_ = f.Close()
		t.Errorf("%s: returned an open file, want nothing opened", what)
	}
	if err == nil {
		t.Errorf("%s: err = nil, want ErrDenied", what)
		return
	}
	text := err.Error() + " " + strings.ReplaceAll(err.Error(), `\`, "/")
	leaked := tr.secrets.Leaks([]byte(text)) != nil
	tr.secrets.AssertAbsent(t, what+": error text", []byte(text))
	for _, p := range outsideForms(tr) {
		if strings.Contains(text, p) {
			leaked = true
			t.Errorf("%s: error text names the outside location", what)
			break
		}
	}
	if !errors.Is(err, confine.ErrDenied) {
		if leaked {
			t.Errorf("%s: error is not ErrDenied", what)
		} else {
			t.Errorf("%s: err = %v, want ErrDenied", what, err)
		}
	}
}

// outsideForms lists the ways the outside location could show up in an error.
func outsideForms(tr tree) []string {
	forms := []string{tr.outsideName, tr.outside, filepath.ToSlash(tr.outside)}
	if real, err := filepath.EvalSymlinks(tr.outside); err == nil {
		forms = append(forms, real, filepath.ToSlash(real))
	}
	return forms
}

// TestF11_A4_resolverDeniesDotDotSegmentAbsoluteNulBackslashDriveUNCADS: every
// path form the F-11 AC4 literal reading refuses is denied by syntax, before any
// file is touched, through both Open and OpenDir; plain relative paths work.
func TestF11_A4_resolverDeniesDotDotSegmentAbsoluteNulBackslashDriveUNCADS(t *testing.T) {
	tr := newTree(t)
	r := openRoot(t, tr.root)

	fileCases := map[string][]string{
		// a ".." segment is denied even when the result stays inside the root
		"dotdot": {
			"..", "../" + tr.outsideName + "/secret.txt", "a/../b.txt", "./a/../b.txt",
			"a/../a/inner.txt", "a/./../b.txt", "a/..", "a/../../" + tr.outsideName + "/secret.txt",
		},
		"absolute": {
			filepath.Join(tr.root, "b.txt"), filepath.ToSlash(filepath.Join(tr.root, "b.txt")),
			filepath.Join(tr.outside, "secret.txt"), "/b.txt", "/a/inner.txt",
		},
		"empty": {""},
		"nul":   {"b.txt\x00", "a/\x00inner.txt", "\x00", "b.txt\x00/../../etc"},
		"backslash": {
			`a\inner.txt`, `\b.txt`, `a\..\b.txt`, `..\` + tr.outsideName + `\secret.txt`,
		},
		"drive": {"C:", "C:b.txt", `C:\b.txt`, "c:/b.txt", "Z:a/inner.txt"},
		"unc": {
			`\\server\share\b.txt`, "//server/share/b.txt", `\\?\C:\b.txt`, `\\.\pipe\x`,
			"//?/C:/b.txt", `\\localhost\c$\b.txt`,
		},
		"ads": {"b.txt:stream", "b.txt::$DATA", "b.txt:stream:$DATA", "a/inner.txt:hidden"},
	}
	for kind, names := range fileCases {
		for _, name := range names {
			f, err := r.Open(name)
			assertDeniedNoLeak(t, tr, "Open["+kind+"] "+strconv.Quote(name), f, err)
		}
	}

	dirCases := map[string][]string{
		"dotdot":    {"..", "a/..", "a/../a", "./a/..", "../" + tr.outsideName},
		"absolute":  {tr.root, filepath.ToSlash(tr.root), tr.outside, "/", "/a"},
		"nul":       {"a\x00", "\x00"},
		"backslash": {`a\`, `\a`, `\`},
		"drive":     {"C:", `C:\`, "c:/", "Z:a"},
		"unc":       {`\\server\share`, "//server/share", `\\?\C:\`, `\\.\pipe`},
		"ads":       {"a:stream", "a::$INDEX_ALLOCATION", "a:$I30:$INDEX_ALLOCATION"},
	}
	for kind, names := range dirCases {
		for _, name := range names {
			f, err := r.OpenDir(name)
			assertDeniedNoLeak(t, tr, "OpenDir["+kind+"] "+strconv.Quote(name), f, err)
		}
	}

	// controls: plain relative paths resolve, and the empty path lists the root
	if got := readVia(t, r, "b.txt"); got != "bee" {
		t.Errorf("Open b.txt = %q, want %q", got, "bee")
	}
	if got := readVia(t, r, "a/inner.txt"); got != "inner" {
		t.Errorf("Open a/inner.txt = %q, want %q", got, "inner")
	}
	for name, want := range map[string][]string{"": {"a", "b.txt"}, "a": {"inner.txt"}} {
		d, err := r.OpenDir(name)
		if err != nil {
			t.Fatalf("OpenDir %q: %v", name, err)
		}
		got, err := d.Readdirnames(-1)
		_ = d.Close()
		if err != nil {
			t.Fatalf("OpenDir %q: list: %v", name, err)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("OpenDir %q lists %q, want %q", name, got, want)
		}
	}
}
