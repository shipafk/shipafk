//go:build windows

package fs_test

import (
	"os"
	"path/filepath"
	"testing"
)

// escapeSymlinkRows is the Windows variant of the AC4 symlink rows (owed on a Windows
// runner: creating symlinks needs the privilege or developer mode; without it the test
// fails, it is never skipped).
func escapeSymlinkRows(t *testing.T, x *denv) []escapeRow {
	t.Helper()
	links := map[string]string{
		`esc`:   `..\outside`,
		`escf`:  `..\outside\secret.txt`,
		`absd`:  x.outside,
		`absf`:  filepath.Join(x.outside, "secret.txt"),
		`absin`: filepath.Join(x.main, "a"),
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(x.main, name)); err != nil {
			t.Fatalf("creating the symlink fixture needs the symlink privilege on this runner: %v", err)
		}
	}
	return []escapeRow{
		{name: "escaping-symlink", dir: "esc", file: "esc/secret.txt", fresh: "esc/new.txt"},
		{name: "escaping-symlink-file", file: "escf", fileOnly: true},
		{name: "absolute-symlink", dir: "absd", file: "absd/secret.txt", fresh: "absd/new.txt"},
		{name: "absolute-symlink-file", file: "absf", fileOnly: true},
		{name: "absolute-symlink-inside", dir: "absin", file: "absin/in.txt", fresh: "absin/new.txt"},
	}
}
