package testkit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestVector_LoadsValidJSON(t *testing.T) {
	b := Vector(t, "frames.json")
	if !json.Valid(b) {
		t.Fatal("frames.json is not valid JSON")
	}
}

func TestFixture_LoadsAFixtureByteForByte(t *testing.T) {
	dir := filepath.Join(RepoRoot(t), "protocol", "fixtures")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("fixtures dir: %v (%d entries)", err, len(entries))
	}
	name := entries[0].Name()
	want, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if got := Fixture(t, name); string(got) != string(want) {
		t.Fatalf("Fixture(%q) differs from the file", name)
	}
}

func TestReadFrom_RefusesNamesThatLeaveTheDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "v"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "v", "ok.json"), []byte("[1]"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := readFrom(root, "v", "ok.json"); err != nil || string(b) != "[1]" {
		t.Fatalf("plain name: %q, %v", b, err)
	}
	for _, name := range []string{"", ".", "..", "../secret.json", "a/../../secret.json", "sub/ok.json", filepath.Join(root, "secret.json")} {
		if _, err := readFrom(root, "v", name); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
	if _, err := readFrom(root, "v", "missing.json"); err == nil {
		t.Error("a missing file gave no error")
	}
}

func TestFindRoot(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := findRoot(deep); err != nil || got != root {
		t.Fatalf("findRoot = %q, %v; want %q", got, err, root)
	}
	if _, err := findRoot(filepath.VolumeName(root) + string(filepath.Separator)); err == nil {
		t.Fatal("a directory tree without go.mod gave a root")
	}
}

func TestRepoRoot_HoldsTheModuleAndTheProtocolDirectory(t *testing.T) {
	root := RepoRoot(t)
	for _, p := range []string{"go.mod", filepath.Join("protocol", "vectors"), filepath.Join("protocol", "fixtures")} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Errorf("%s missing under the repo root: %v", p, err)
		}
	}
}
