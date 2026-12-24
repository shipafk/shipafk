//go:build windows

package env

import (
	"errors"
	iofs "io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// ownerOnly gives the new file an access list with one entry, for the user the server runs
// as, and takes nothing over from the folder.
func ownerOnly(_ *os.File, name string, _ iofs.FileMode) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(name, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// renameOver runs rename over target. A read-only file cannot be replaced on Windows, so the
// attribute is taken off for the rename and put on whichever file then has the name: the new
// one, or the old one when the rename failed.
func renameOver(rename func() error, target string, old iofs.FileMode) error {
	if old.Perm()&0o200 != 0 {
		return rename()
	}
	if err := os.Chmod(target, 0o600); err != nil {
		return err
	}
	err := rename()
	cerr := os.Chmod(target, 0o400)
	if err != nil {
		return errors.Join(err, cerr)
	}
	// The content is replaced: a failure to set the attribute again must not say otherwise.
	return nil
}
