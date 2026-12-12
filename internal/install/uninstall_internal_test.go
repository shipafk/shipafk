package install

import (
	"os"
	"path/filepath"
	"testing"
)

// A non-empty directory cannot be removed on any OS, which stands in for a Windows
// executable that is locked while it runs.
func TestF05_edge_removeBinaryToleratesOnlyTheRunningProgramOnWindows(t *testing.T) {
	locked := func() string {
		d := filepath.Join(t.TempDir(), "cli.exe")
		if err := os.MkdirAll(filepath.Join(d, "x"), 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, c := range []struct {
		goos    string
		running bool
		kept    bool
		fails   bool
	}{
		{"windows", true, true, false},
		{"windows", false, false, true},
		{"linux", true, false, true},
		{"darwin", true, false, true},
	} {
		kept, err := removeBinary(locked(), c.goos, c.running)
		if kept != c.kept || (err != nil) != c.fails {
			t.Errorf("removeBinary(locked, %s, running %v) = kept %v, err %v; want kept %v, error %v", c.goos, c.running, kept, err, c.kept, c.fails)
		}
	}

	gone := filepath.Join(t.TempDir(), "absent")
	if kept, err := removeBinary(gone, "windows", true); kept || err != nil {
		t.Errorf("removeBinary of a missing file = kept %v, err %v; want neither", kept, err)
	}
	f := filepath.Join(t.TempDir(), "bin")
	if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if kept, err := removeBinary(f, "windows", true); kept || err != nil || exists(f) {
		t.Errorf("removeBinary of a plain file = kept %v, err %v, still there %v; want it deleted", kept, err, exists(f))
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
