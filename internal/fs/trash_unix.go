//go:build !windows

package fs

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameAt moves the entry name of the opened folder src to newname in the opened folder
// dst; neither name is followed if it is a symlink. Across volumes it fails with EXDEV.
func renameAt(src *os.File, name string, dst *os.File, newname string) error {
	return os.NewSyscallError("renameat", unix.Renameat(int(src.Fd()), name, int(dst.Fd()), newname))
}

// readlinkAt reads the symlink name of the opened folder dir.
func readlinkAt(dir *os.File, name string) (string, error) {
	for n := 256; ; n *= 2 {
		buf := make([]byte, n)
		got, err := unix.Readlinkat(int(dir.Fd()), name, buf)
		if err != nil {
			return "", os.NewSyscallError("readlinkat", err)
		}
		if got < n {
			return string(buf[:got]), nil
		}
	}
}
