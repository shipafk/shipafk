package fs

import "os"

// renameAt has no Windows form that stays inside the opened folders, so a delete always
// copies into the trash then removes the source, both through confine.
func renameAt(*os.File, string, *os.File, string) error { return errNoRenameAt }

// readlinkAt refuses: a link inside a deleted tree keeps the delete from happening.
func readlinkAt(*os.File, string) (string, error) { return "", errNotFile }
