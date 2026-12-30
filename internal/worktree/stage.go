package worktree

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/shipafk/shipafk/internal/git"
)

const (
	gitlinkMode = "160000" // a submodule in the lists of git
	copyWorkers = 8
)

var (
	errManyFiles = errors.New("too many files changed")
	errMoving    = errors.New("the files changed while they were read")
)

// stage brings the index file up to the files of the checkout in dir: the tracked ones, and
// the others that git does not ignore, up to maxSnapshotFile each.
//
// git only says which files these are. It opens a file by its path a moment after it looked
// at it, and would follow a folder that has become a link in between to a place outside. So
// it gets copies, which are read through a handle of dir that nothing outside is reached by.
func (s *Service) stage(ctx context.Context, dir, index string) error {
	run := func(c git.Cmd) (git.Result, error) {
		c.Dir, c.IndexFile = dir, index
		return s.cfg.Git.Run(ctx, c)
	}
	update := func(workTree, how string, names []string) error {
		if len(names) == 0 {
			return nil
		}
		_, err := run(git.Cmd{Sub: "update-index", Args: []string{how, "-z", "--stdin"},
			Stdin: []byte(strings.Join(names, "\x00") + "\x00"), WorkTree: workTree})
		return err
	}

	res, err := run(git.Cmd{Sub: "diff-files", Args: []string{"--raw", "-z", "--ignore-submodules=dirty"}, ReadOnly: true})
	if err != nil {
		return err
	}
	if res.StdoutTruncated {
		return errManyFiles
	}
	changed, gone, modules := changedInIndex(string(res.Stdout))

	from, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer from.Close()
	copies := filepath.Join(filepath.Dir(index), "files")
	if err := os.Mkdir(copies, 0o700); err != nil {
		return err
	}
	to, err := os.OpenRoot(copies)
	if err != nil {
		return err
	}
	defer to.Close()

	add, missing, err := copyFiles(ctx, from, to, changed, 0)
	if err != nil {
		return err
	}
	gone = append(gone, missing...)
	// First, because a file may be where a folder was, or the other way round.
	if err := update("", "--force-remove", gone); err != nil {
		return err
	}
	res, err = run(git.Cmd{Sub: "ls-files", Args: []string{"--others", "--exclude-standard", "-z"}, ReadOnly: true})
	if err != nil {
		return err
	}
	// A name that ends with "/" is a repository of its own.
	others := slices.DeleteFunc(s.records(res), func(name string) bool { return strings.HasSuffix(name, "/") })
	others, _, err = copyFiles(ctx, from, to, others, maxSnapshotFile)
	if err != nil {
		return err
	}
	if err := update(copies, "--add", append(add, others...)); err != nil {
		return err
	}
	if len(modules) == 0 {
		return nil
	}
	// Of a submodule git reads only which commit it is at. Nothing else may have come in.
	if err := update("", "--add", modules); err != nil {
		return err
	}
	args := []string{"--stage", "-z", "--"}
	for _, name := range modules {
		args = append(args, ":(literal)"+name)
	}
	if res, err = run(git.Cmd{Sub: "ls-files", Args: args, ReadOnly: true}); err != nil {
		return err
	}
	for record := range strings.SplitSeq(strings.TrimSuffix(string(res.Stdout), "\x00"), "\x00") {
		if record != "" && !strings.HasPrefix(record, gitlinkMode+" ") {
			return errMoving
		}
	}
	return nil
}

// changedInIndex reads git diff-files --raw -z: ":mode mode id id status", then the name. A
// file with a conflict has two records.
func changedInIndex(out string) (changed, gone, modules []string) {
	records := strings.Split(out, "\x00")
	seen := map[string]bool{}
	for i := 0; i+1 < len(records); i += 2 {
		f, name := strings.Fields(records[i]), records[i+1]
		if len(f) < 5 || seen[name] {
			continue
		}
		seen[name] = true
		switch {
		case f[4] == "D":
			gone = append(gone, name)
		case f[1] == gitlinkMode:
			modules = append(modules, name)
		default:
			changed = append(changed, name)
		}
	}
	return changed, gone, modules
}

// copyFiles copies the files names, a few at a time, and says which of them were copied and
// which were not.
func copyFiles(ctx context.Context, from, to *os.Root, names []string, limit int64) (copied, left []string, err error) {
	done, errs := make([]bool, len(names)), make([]error, copyWorkers)
	var next atomic.Int64
	var working sync.WaitGroup
	for w := range copyWorkers {
		working.Go(func() {
			for errs[w] == nil {
				i := int(next.Add(1)) - 1
				if i >= len(names) {
					return
				}
				done[i], errs[w] = copyFile(ctx, from, to, names[i], limit)
			}
		})
	}
	working.Wait()
	for i, name := range names {
		if done[i] {
			copied = append(copied, name)
		} else {
			left = append(left, name)
		}
	}
	return copied, left, errors.Join(errs...)
}

// copyFile copies the regular file or the link name to the same name in to. It is false when
// there is no such file, or when it is larger than limit; 0 is no limit.
func copyFile(ctx context.Context, from, to *os.Root, name string, limit int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	name = filepath.FromSlash(name)
	info, err := from.Lstat(name)
	if err != nil {
		return false, absent(from, name, err)
	}
	isLink := info.Mode()&fs.ModeSymlink != 0
	if !isLink && !info.Mode().IsRegular() {
		return false, nil
	}
	if err := to.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return false, errMoving // a file of that name was copied before
	}
	if isLink {
		target, err := from.Readlink(name)
		if err != nil {
			return false, absent(from, name, err)
		}
		return true, to.Symlink(target, name)
	}
	// O_NONBLOCK: a pipe that took the file's place is opened at once, and refused below.
	in, err := from.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, absent(from, name, err)
	}
	defer in.Close()
	if info, err = in.Stat(); err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || limit > 0 && info.Size() > limit {
		return false, nil
	}
	// Of the permissions, git keeps only whether the owner may run the file.
	out, err := to.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600|info.Mode().Perm()&0o100)
	if err != nil {
		return false, err
	}
	_, err = io.Copy(out, reading{ctx, in})
	return err == nil, errors.Join(err, out.Close())
}

// absent is nil when err means that name is not a file of the checkout: it is gone, or a
// folder above it is a link. git does not look behind a link either.
func absent(root *os.Root, name string, err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	for up := filepath.Dir(name); up != "."; up = filepath.Dir(up) {
		if info, failed := root.Lstat(up); failed == nil && info.Mode()&fs.ModeSymlink != 0 {
			return nil
		}
	}
	return err
}

// reading stops a long copy when its context ends.
type reading struct {
	ctx context.Context
	r   io.Reader
}

func (r reading) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
