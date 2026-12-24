// Package confine resolves every file path the daemon touches inside one
// project root (SPEC 8.3, F-11 AC4).
//
// A Root holds an os.Root handle, so every lookup is made relative to the
// directory opened by OpenRoot, component by component, with symlinks
// resolved by the kernel-backed os.Root walk (no check-then-open). On top of
// os.Root the resolver refuses by syntax, before any file is touched: the
// empty path, absolute paths, any ".." segment (even one that stays inside),
// NUL, backslash, ':' (drive letters and alternate data streams) and, on
// Windows, reserved device names. os.Root itself refuses symlinks that leave
// the root and every absolute symlink. Only regular files (Open) and
// directories (OpenDir) are returned for reading.
//
// The write side (Create, Mkdir, Rename, Remove, RemoveAll) applies the same
// rules and also refuses the root itself as a target. None of them follows a
// symlink in the last path element: they act on the link entry, which lies
// inside the root. Stat and Lstat describe a name without opening it.
package confine

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// ErrDenied is returned for every path the resolver refuses; callers map it
// to permission_denied. It never carries the path, a symlink target or any
// file content.
var ErrDenied = errors.New("permission denied")

// Root is one project root (main checkout or session worktree).
type Root struct {
	root *os.Root
}

// OpenRoot opens the directory dir as a confinement root. Later moves of dir,
// or a symlink put in its place, do not change which tree the Root reads.
func OpenRoot(dir string) (*Root, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Root{root: r}, nil
}

// Close releases the root handle.
func (r *Root) Close() error { return r.root.Close() }

// Open opens the regular file name, relative to the root, for reading.
func (r *Root) Open(name string) (*os.File, error) {
	return r.open(name, func(m fs.FileMode) bool { return m.IsRegular() })
}

// OpenDir opens the directory name, relative to the root, for listing; the
// empty name is the root itself.
func (r *Root) OpenDir(name string) (*os.File, error) {
	if name == "" {
		name = "."
	}
	return r.open(name, fs.FileMode.IsDir)
}

// open validates name, opens it through the root handle and keeps it only if
// its type, taken from the open handle, satisfies want.
func (r *Root) open(name string, want func(fs.FileMode) bool) (*os.File, error) {
	if !valid(name) {
		return nil, ErrDenied
	}
	// O_NONBLOCK: opening a FIFO with no writer returns at once instead of
	// blocking; the type check below then refuses it. Windows ignores it.
	f, err := r.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fail("open", name, err)
	}
	st, err := f.Stat()
	if err != nil || !want(st.Mode()) {
		_ = f.Close()
		return nil, ErrDenied
	}
	return f, nil
}

// Stat describes name, following symlinks that stay inside the root.
func (r *Root) Stat(name string) (fs.FileInfo, error) {
	return r.stat("stat", name, r.root.Stat)
}

// Lstat describes name; a symlink in the last element is described itself.
func (r *Root) Lstat(name string) (fs.FileInfo, error) {
	return r.stat("lstat", name, r.root.Lstat)
}

// Readlink returns the target of the symlink name, as it is written. Nothing is followed
// in the last element.
func (r *Root) Readlink(name string) (string, error) {
	if !valid(name) {
		return "", ErrDenied
	}
	target, err := r.root.Readlink(name)
	if err != nil {
		return "", fail("readlink", name, err)
	}
	return target, nil
}

func (r *Root) stat(op, name string, st func(string) (fs.FileInfo, error)) (fs.FileInfo, error) {
	if !valid(name) {
		return nil, ErrDenied
	}
	fi, err := st(name)
	if err != nil {
		return nil, fail(op, name, err)
	}
	return fi, nil
}

// Create creates the regular file name and opens it for writing. Any existing
// entry of that name, a symlink included, gives fs.ErrExist, so Create never
// truncates a file or writes through a link. An atomic save creates a
// temporary name in the target's directory and then Renames it.
func (r *Root) Create(name string, perm fs.FileMode) (*os.File, error) {
	if !mutable(name) {
		return nil, ErrDenied
	}
	f, err := r.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return nil, fail("create", name, err)
	}
	return f, nil
}

// Mkdir creates the directory name.
func (r *Root) Mkdir(name string, perm fs.FileMode) error {
	if !mutable(name) {
		return ErrDenied
	}
	return fail("mkdir", name, r.root.Mkdir(name, perm))
}

// Rename moves oldname to newname, both inside the root. As os.Rename, it
// replaces an existing newname that is not a directory.
func (r *Root) Rename(oldname, newname string) error {
	if !mutable(oldname) || !mutable(newname) {
		return ErrDenied
	}
	err := fail("rename", newname, r.root.Rename(oldname, newname))
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: pe.Err}
	}
	return err
}

// Remove removes the file or empty directory name.
func (r *Root) Remove(name string) error {
	if !mutable(name) {
		return ErrDenied
	}
	return fail("remove", name, r.root.Remove(name))
}

// RemoveAll removes name and everything below it without following symlinks;
// a missing name is not an error.
func (r *Root) RemoveAll(name string) error {
	if !mutable(name) {
		return ErrDenied
	}
	return fail("removeall", name, r.root.RemoveAll(name))
}

// fail maps an os.Root error. A missing or already existing name keeps its fs
// error, carrying only the caller's relative name: os.Root reports an escape
// before any lookup beyond it, so such a name is inside the root. Every other
// failure, escapes included, is ErrDenied.
func fail(op, name string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	case errors.Is(err, fs.ErrExist):
		return &fs.PathError{Op: op, Path: name, Err: fs.ErrExist}
	}
	return ErrDenied
}

// mutable reports whether name may be created, moved or removed: it passes
// valid and is not the root itself.
func mutable(name string) bool {
	return valid(name) && path.Clean(name) != "."
}

// valid reports whether name is a plain slash-separated relative path with no
// ".." segment and none of the forms SPEC 8.3 and F-11 AC4 refuse.
func valid(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\x00\\:") {
		return false
	}
	if slices.Contains(strings.Split(name, "/"), "..") {
		return false
	}
	// On Windows this also refuses reserved device names (CON, NUL, COM1, ...).
	return filepath.IsLocal(filepath.FromSlash(name))
}
