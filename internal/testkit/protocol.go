package testkit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// RepoRoot returns the directory of the module the test runs in: the nearest directory
// above the test's working directory that holds a go.mod.
func RepoRoot(t testing.TB) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("testkit: working directory: %v", err)
	}
	root, err := findRoot(wd)
	if err != nil {
		t.Fatalf("testkit: %v", err)
	}
	return root
}

func findRoot(dir string) (string, error) {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", errors.New("no go.mod above " + dir)
		}
		d = parent
	}
}

// Vector returns the bytes of protocol/vectors/<name>, for example Vector(t, "frames.json").
func Vector(t testing.TB, name string) []byte {
	t.Helper()
	return load(t, filepath.Join("protocol", "vectors"), name)
}

// Fixture returns the bytes of protocol/fixtures/<name>, for example
// Fixture(t, "action.cancel.params.json").
func Fixture(t testing.TB, name string) []byte {
	t.Helper()
	return load(t, filepath.Join("protocol", "fixtures"), name)
}

func load(t testing.TB, sub, name string) []byte {
	t.Helper()
	b, err := readFrom(RepoRoot(t), sub, name)
	if err != nil {
		t.Fatalf("testkit: %v", err)
	}
	return b
}

// readFrom reads root/sub/name. name must be a plain file name, so a test cannot reach
// outside the directory by accident.
func readFrom(root, sub, name string) ([]byte, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return nil, fmt.Errorf("%q is not a plain file name", name)
	}
	return os.ReadFile(filepath.Join(root, sub, name))
}
