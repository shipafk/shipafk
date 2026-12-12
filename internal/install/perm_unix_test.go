//go:build unix

package install_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/install"
)

func TestF05_A1_installedFilesAreOwnerOnlyAndBinariesExecutable(t *testing.T) {
	r := newRig(t)
	r.mustInstall(install.Options{})

	snap := snapshot(t, r.layout.Keys)
	if len(snap) == 0 {
		t.Fatal("no key files written")
	}
	for name, e := range snap {
		if e.mode.Perm()&0o077 != 0 {
			t.Errorf("key file %s has mode %v, want owner only", name, e.mode.Perm())
		}
	}
	for _, d := range []string{r.layout.Data, r.layout.Keys} {
		if fi, err := statMode(d); err != nil || fi&0o077 != 0 {
			t.Errorf("directory %s has mode %v (%v), want owner only", d, fi, err)
		}
	}
	for _, p := range []string{r.cliPath, r.daemonPath} {
		m, err := statMode(p)
		if err != nil || m&0o100 == 0 || m&0o022 != 0 {
			t.Errorf("binary %s has mode %v (%v), want executable by the owner and not writable by others", filepath.Base(p), m, err)
		}
	}
}

func statMode(path string) (fs.FileMode, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Mode().Perm(), nil
}
