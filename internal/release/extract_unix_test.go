//go:build !windows

package release

import (
	"archive/tar"
	"os"
	"path/filepath"
	"testing"
)

func TestF05_A3_extractNormalizesFileMode(t *testing.T) {
	for _, goos := range allOS {
		t.Run(goos, func(t *testing.T) {
			cli, daemon := binNames(goos)
			entries := []entry{
				{name: cli, body: []byte("a"), kind: tar.TypeReg, mode: 0o7777},
				{name: daemon, body: []byte("b"), kind: tar.TypeReg, mode: 0},
			}
			_, dest := layout(t)
			if err := Extract(goos, makeArchive(t, goos, entries), dest); err != nil {
				t.Fatalf("Extract(%s): %v", goos, err)
			}
			for _, e := range entries {
				fi, err := os.Lstat(filepath.Join(dest, e.name))
				if err != nil {
					t.Fatal(err)
				}
				m := fi.Mode()
				if m&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
					t.Errorf("%q kept special bits from the archive: %v", e.name, m)
				}
				if m.Perm()&0o022 != 0 {
					t.Errorf("%q is group or world writable: %v", e.name, m)
				}
				if m.Perm()&0o700 != 0o700 {
					t.Errorf("%q is not owner read, write and execute: %v", e.name, m)
				}
			}
		})
	}
}
