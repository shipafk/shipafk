//go:build !windows

package env

import (
	iofs "io/fs"
	"os"
)

// ownerOnly gives the new file the mode 0600, or less where the file it replaces had less.
func ownerOnly(f *os.File, _ string, old iofs.FileMode) error {
	return f.Chmod(old.Perm() & 0o600)
}

// renameOver runs rename; a mode never stands in its way here.
func renameOver(rename func() error, _ string, _ iofs.FileMode) error {
	return rename()
}
