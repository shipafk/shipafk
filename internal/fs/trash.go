package fs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	trashDir  = "trash"            // <data>/trash/<project_id>/<unix_ms>-<name> (MINOR, SPEC 5.3)
	trashKeep = 7 * 24 * time.Hour // F-11: deletes stay in the trash for 7 days
	nameMax   = 255                // bytes in one file name on common file systems
)

// errNoRenameAt makes a delete copy then remove where the OS has no rename between two
// opened folders (trash_windows.go).
var errNoRenameAt = errors.New("fs: no rename between opened folders")

// delete answers fs.delete: the entry moves to <data>/trash/<project_id>/<unix_ms>-<name>
// (time from the clock). The root and .git are refused. There is no restore method.
func (w *Writer) delete(ctx context.Context, req *rpc.Request) (any, error) {
	var p writeParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	if err := w.Trash(ctx, req, p.ProjectID, p.Root, p.Path); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// Trash moves the entry p of a checkout to the trash, with every check of fs.delete. req is
// the caller's request; its principal decides the access.
func (w *Writer) Trash(ctx context.Context, req *rpc.Request, projectID, root, p string) error {
	if !id.Valid(projectID) {
		return errParams
	}
	c, err := w.s.open(ctx, req, projectID, root)
	if err != nil {
		return err
	}
	defer c.close()
	fi, err := c.mutable(p)
	if err != nil {
		return err
	}
	dir, base := path.Split(path.Clean(p))
	dir = cleanDir(dir)
	unlock := w.locks.lock(c.canon+"\x00"+path.Clean(p), "trash\x00"+projectID)
	defer unlock()
	tdir := filepath.Join(w.s.cfg.DataDir, trashDir, projectID)
	if err := os.MkdirAll(tdir, 0o700); err != nil {
		return err
	}
	troot, err := os.OpenRoot(tdir)
	if err != nil {
		return err
	}
	defer troot.Close()
	name, err := freeName(troot, w.cfg.Clock.Now().UnixMilli(), base)
	if err != nil {
		return err
	}
	parent, err := c.root.OpenDir(dir)
	if err != nil {
		return pathErr(err)
	}
	defer parent.Close()
	// The parent must still hold the entry checked above.
	if got, err := c.root.Lstat(p); err != nil || !os.SameFile(got, fi) {
		return errConflict
	}
	err = w.step("trash-rename")
	if err == nil {
		err = w.renameInto(parent, base, tdir, name)
	}
	if errors.Is(err, syscall.EXDEV) || errors.Is(err, errNoRenameAt) {
		err = w.copyThenRemove(c, path.Join(dir, base), troot, name)
	}
	return err
}

// freeName is <ms>-<base>, the base cut to fit one file name, with ms raised by one until
// the name is free: two deletes of one name in one millisecond both stay. The caller holds
// the project's trash lock and only the daemon writes in the trash.
func freeName(troot *os.Root, ms int64, base string) (string, error) {
	for range 1000 {
		name := strconv.FormatInt(ms, 10) + "-"
		name += cutName(base, nameMax-len(name))
		if _, err := troot.Lstat(name); errors.Is(err, iofs.ErrNotExist) {
			return name, nil
		} else if err != nil {
			return "", err
		}
		ms++
	}
	return "", errors.New("fs: no free trash name")
}

// cutName is s cut to at most n bytes on a rune boundary.
func cutName(s string, n int) string {
	for len(s) > n {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}

func (w *Writer) renameInto(parent *os.File, base, tdir, name string) error {
	dst, err := os.Open(tdir)
	if err != nil {
		return err
	}
	defer dst.Close()
	return renameAt(parent, base, dst, name)
}

// copyThenRemove moves src across volumes: a full copy into the trash, then the source is
// removed. A failed copy removes its partial trash entry and leaves the source whole.
func (w *Writer) copyThenRemove(c *call, src string, troot *os.Root, name string) error {
	if err := w.copyTree(c, src, troot, name); err != nil {
		_ = troot.RemoveAll(name)
		return err
	}
	if err := c.root.RemoveAll(src); err != nil {
		return pathErr(err)
	}
	return nil
}

// copyTree copies the entry src of the root to name in the trash, symlinks as links. A
// special file (device, socket, FIFO) is refused (MINOR).
func (w *Writer) copyTree(c *call, src string, troot *os.Root, name string) error {
	fi, err := c.root.Lstat(src)
	if err != nil {
		return pathErr(err)
	}
	switch {
	case fi.IsDir():
		d, err := c.root.OpenDir(src)
		if err != nil {
			return pathErr(err)
		}
		des, err := d.ReadDir(-1)
		_ = d.Close()
		if err != nil {
			return err
		}
		if err := troot.Mkdir(name, 0o700); err != nil {
			return err
		}
		for _, de := range des {
			if err := w.copyTree(c, path.Join(src, de.Name()), troot, path.Join(name, de.Name())); err != nil {
				return err
			}
		}
		return troot.Chmod(name, fi.Mode()&keepModes)
	case fi.Mode()&iofs.ModeSymlink != 0:
		dir, base := path.Split(src)
		d, err := c.root.OpenDir(cleanDir(dir))
		if err != nil {
			return pathErr(err)
		}
		defer d.Close()
		target, err := readlinkAt(d, base)
		if err != nil {
			return err
		}
		return troot.Symlink(target, name)
	case fi.Mode().IsRegular():
		if err := w.step("trash-copy"); err != nil {
			return err
		}
		in, err := c.root.Open(src)
		if err != nil {
			return pathErr(err)
		}
		defer in.Close()
		out, err := troot.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode()&keepModes)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, out.Sync(), out.Close())
	}
	return errNotFile
}

// PurgeTrash removes every entry of <dataDir>/trash/<project_id>/ whose <unix_ms> name
// prefix lies more than 7 days before now. Projects go in name order. F-18 reuses it.
func PurgeTrash(dataDir string, now time.Time) error {
	tr := filepath.Join(dataDir, trashDir)
	projects, err := os.ReadDir(tr)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, pd := range projects {
		if !pd.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(tr, pd.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			lead, _, ok := strings.Cut(e.Name(), "-")
			ms, err := strconv.ParseInt(lead, 10, 64)
			if !ok || err != nil || now.Sub(time.UnixMilli(ms)) <= trashKeep {
				continue
			}
			if err := os.RemoveAll(filepath.Join(tr, pd.Name(), e.Name())); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// StartPurge purges the trash once before it returns, then every 24 h on the clock until
// ctx ends. It returns the first purge's error; the daily purge goes on either way.
func (w *Writer) StartPurge(ctx context.Context) error {
	err := PurgeTrash(w.s.cfg.DataDir, w.cfg.Clock.Now())
	go func() {
		for {
			t := w.cfg.Clock.NewTimer(24 * time.Hour)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C():
			}
			if err := PurgeTrash(w.s.cfg.DataDir, w.cfg.Clock.Now()); err != nil {
				w.s.log.Warn("fs: trash purge failed", "error_type", fmt.Sprintf("%T", err))
			}
		}
	}()
	return err
}
