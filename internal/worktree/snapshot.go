// Snapshots of a session's worktree (F-39): the files as they are at one moment, stored as
// a git commit whose parent is the commit that is checked out. Taking one touches neither
// the files nor the index nor the branch. A snapshot is kept under refs/worktree/, which
// only its own worktree sees and which git removes together with the worktree.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	// maxSnapshotFile is the largest file that git does not track and a snapshot still holds.
	maxSnapshotFile = 10 << 20
	maxSnapshots    = 100 // kept for one worktree
	snapshotRefs    = "refs/worktree/" + brand.Slug + "/"
)

var (
	errNoSnapshot = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "The files of that moment were not kept."}
	errMoved      = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "The branch of this session was rebased or changed since, so its files cannot go back to that moment."}
	errGitBusy    = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "A merge or rebase is not finished in this worktree. Finish or stop it first."}
	errInTheWay   = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "Files that git ignores are in the way, so nothing was changed."}

	snapshotAuthor = &git.Signature{Name: brand.Name, Email: brand.Slug + "@localhost"}
)

// tempIndex copies the index of the checkout in dir to a new file, so that git finds the
// files it already knows without reading them again. remove deletes it.
func (s *Service) tempIndex(ctx context.Context, dir string) (name string, remove func(), err error) {
	out, err := s.cfg.Git.RevParse(ctx, dir, "--git-path", "index")
	if err != nil {
		return "", nil, fmt.Errorf("worktree: find the index: %w", err)
	}
	index := strings.TrimSpace(out)
	if !filepath.IsAbs(index) {
		index = filepath.Join(dir, index)
	}
	tmp, err := os.MkdirTemp("", "index-*")
	if err != nil {
		return "", nil, errors.New("worktree: no temporary folder for an index")
	}
	remove = func() { _ = os.RemoveAll(tmp) }
	name = filepath.Join(tmp, "index")
	if err := copyIndex(index, name); err != nil {
		remove()
		return "", nil, errors.New("worktree: the index could not be copied")
	}
	return name, remove, nil
}

func copyIndex(from, to string) error {
	in, err := os.Open(from)
	if errors.Is(err, os.ErrNotExist) {
		return nil // git makes one
	}
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// Snapshot stores the state of the checkout in dir and returns its commit. Files that git
// ignores are left out, and so are untracked files over maxSnapshotFile. Nothing refers to
// the commit until KeepSnapshot does.
func (s *Service) Snapshot(ctx context.Context, dir string) (commit string, err error) {
	index, remove, err := s.tempIndex(ctx, dir)
	if err != nil {
		return "", err
	}
	defer remove()
	run := func(stdin []byte, sub string, args ...string) (string, error) {
		res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: sub, Args: args, IndexFile: index, Stdin: stdin, Author: snapshotAuthor})
		if err != nil {
			return "", fmt.Errorf("worktree: snapshot: %w", err)
		}
		return strings.TrimSpace(string(res.Stdout)), nil
	}
	if _, err := run(nil, "add", "-u", "--", ":/"); err != nil {
		return "", err
	}
	res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "ls-files", IndexFile: index, ReadOnly: true,
		Args: []string{"--others", "--exclude-standard", "-z"}})
	if err != nil {
		return "", fmt.Errorf("worktree: snapshot: %w", err)
	}
	var added strings.Builder
	for _, name := range s.records(res) {
		if strings.HasSuffix(name, "/") {
			continue // a repository of its own
		}
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || info.Size() > maxSnapshotFile || !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		added.WriteString(name + "\x00")
	}
	if added.Len() > 0 {
		if _, err := run([]byte(added.String()), "update-index", "--add", "-z", "--stdin"); err != nil {
			return "", err
		}
	}
	tree, err := run(nil, "write-tree")
	if err != nil {
		return "", err
	}
	return run([]byte("snapshot\n"), "commit-tree", "--no-gpg-sign", "-p", "HEAD", tree)
}

func snapshotRef(seq int64) string { return snapshotRefs + strconv.FormatInt(seq, 10) }

// KeepSnapshot keeps a snapshot of the checkout in dir under the number of an event, and
// lets the oldest ones go when there are more than maxSnapshots.
func (s *Service) KeepSnapshot(ctx context.Context, dir string, seq int64, commit string) error {
	if _, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "update-ref", Args: []string{snapshotRef(seq), commit}}); err != nil {
		return fmt.Errorf("worktree: keep a snapshot: %w", err)
	}
	res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "for-each-ref", ReadOnly: true, Args: []string{"--format=%(refname)", snapshotRefs}})
	if err != nil {
		return fmt.Errorf("worktree: list the snapshots: %w", err)
	}
	var numbers []int64
	for name := range strings.FieldsSeq(string(res.Stdout)) {
		if n, err := strconv.ParseInt(strings.TrimPrefix(name, snapshotRefs), 10, 64); err == nil {
			numbers = append(numbers, n)
		}
	}
	slices.Sort(numbers)
	for len(numbers) > maxSnapshots {
		if _, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "update-ref", Args: []string{"-d", snapshotRef(numbers[0])}}); err != nil {
			return fmt.Errorf("worktree: drop a snapshot: %w", err)
		}
		numbers = numbers[1:]
	}
	return nil
}

// SnapshotOf returns the snapshot that was kept under the number of an event.
func (s *Service) SnapshotOf(ctx context.Context, dir string, seq int64) (string, error) {
	commit, ok, err := s.commitOf(ctx, dir, snapshotRef(seq))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errNoSnapshot
	}
	return commit, nil
}

// SnapshotBase is the commit that was checked out when a snapshot was taken.
func (s *Service) SnapshotBase(ctx context.Context, dir, snapshot string) (string, error) {
	commit, ok, err := s.commitOf(ctx, dir, snapshot+"^1")
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errNoSnapshot
	}
	return commit, nil
}

// Restore puts the files of the checkout in dir, and the commit its branch is at, back to
// the snapshot to. now is a snapshot of the present state, taken by the caller just before.
// What was staged is not staged afterwards. It returns how many files changed. When it
// refuses, nothing was changed.
func (s *Service) Restore(ctx context.Context, dir, now, to string) (changed int, err error) {
	head, target, err := s.restorable(ctx, dir, now, to)
	if err != nil {
		return 0, err
	}
	if changed, err = s.Apply(ctx, dir, now, to); err != nil {
		return 0, err
	}
	if head != target {
		if _, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "update-ref", Author: snapshotAuthor,
			Args: []string{"-m", "rewind", "HEAD", target, head}}); err != nil {
			// The files go back too, so that the branch and the files still belong together.
			_, undo := s.Apply(context.WithoutCancel(ctx), dir, to, now)
			return 0, errors.Join(fmt.Errorf("worktree: move the branch: %w", err), undo)
		}
	}
	if _, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "reset", Args: []string{"-q", "--mixed"}}); err != nil {
		return changed, fmt.Errorf("worktree: renew the index: %w", err)
	}
	return changed, nil
}

// CanRestore says whether Restore would refuse, and changes nothing.
func (s *Service) CanRestore(ctx context.Context, dir, now, to string) error {
	if _, _, err := s.restorable(ctx, dir, now, to); err != nil {
		return err
	}
	fields, err := s.differences(ctx, dir, now, to)
	if err == nil && blocked(dir, fields) {
		err = errInTheWay
	}
	return err
}

// restorable returns the commit that is checked out and the one of the snapshot to, when the
// branch can move from one to the other without losing the way back.
func (s *Service) restorable(ctx context.Context, dir, now, to string) (head, target string, err error) {
	if err := s.quiet(ctx, dir); err != nil {
		return "", "", err
	}
	if head, err = s.SnapshotBase(ctx, dir, now); err != nil {
		return "", "", err
	}
	if target, err = s.SnapshotBase(ctx, dir, to); err != nil {
		return "", "", err
	}
	if head == target {
		return head, target, nil
	}
	back, err := s.ancestor(ctx, dir, target, head)
	if err != nil {
		return "", "", err
	}
	forth, err := s.ancestor(ctx, dir, head, target)
	if err != nil {
		return "", "", err
	}
	if !back && !forth {
		return "", "", errMoved
	}
	return head, target, nil
}

// differences is a status and a name in turn, for each file that differs between two trees.
func (s *Service) differences(ctx context.Context, dir, from, to string) ([]string, error) {
	res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "diff-tree", ReadOnly: true,
		Args: []string{"-r", "--no-commit-id", "--name-status", "--no-renames", "-z", from, to}})
	if err != nil {
		return nil, fmt.Errorf("worktree: compare two snapshots: %w", err)
	}
	return s.records(res), nil
}

// Apply changes the files of the checkout in dir from the tree of from, which they have now,
// to the tree of to. The index and the branch stay. git checks everything first, so either
// every file changes or none does.
func (s *Service) Apply(ctx context.Context, dir, from, to string) (changed int, err error) {
	fields, err := s.differences(ctx, dir, from, to)
	if err != nil {
		return 0, err
	}
	if changed = len(fields) / 2; changed == 0 {
		return 0, nil
	}
	if blocked(dir, fields) {
		return 0, errInTheWay
	}
	index, remove, err := s.tempIndex(ctx, dir)
	if err != nil {
		return 0, err
	}
	defer remove()
	if _, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "read-tree", IndexFile: index, Args: []string{"--reset", from}}); err != nil {
		return 0, fmt.Errorf("worktree: read a snapshot: %w", err)
	}
	// Exits 1 when a file differs; the next step then refuses it.
	_, _ = s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "update-index", IndexFile: index, Args: []string{"-q", "--refresh"}})
	if _, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "read-tree", IndexFile: index, Args: []string{"-m", "-u", from, to}}); err != nil {
		s.log.Warn("a snapshot was not applied", "error", err)
		return 0, errInTheWay
	}
	return changed, nil
}

// blocked says whether a file that is not in the present snapshot is where a file comes
// back: one that git ignores, or one that was too large. git would overwrite an ignored
// file without a word. fields are statuses and names in turn.
func blocked(dir string, fields []string) bool {
	gone := map[string]bool{}
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == "D" {
			gone[fields[i+1]] = true
		}
	}
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] != "A" {
			continue
		}
		name := fields[i+1]
		if entryExists(filepath.Join(dir, filepath.FromSlash(name))) && !isFolder(dir, name) {
			return true
		}
		for up := path.Dir(name); up != "."; up = path.Dir(up) {
			if !gone[up] && entryExists(filepath.Join(dir, filepath.FromSlash(up))) && !isFolder(dir, up) {
				return true
			}
		}
	}
	return false
}

func isFolder(dir, name string) bool {
	info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name)))
	return err == nil && info.IsDir()
}

// quiet refuses a checkout in which a merge, rebase, cherry-pick or revert waits.
func (s *Service) quiet(ctx context.Context, dir string) error {
	for _, name := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		out, err := s.cfg.Git.RevParse(ctx, dir, "--git-path", name)
		if err != nil {
			return fmt.Errorf("worktree: read the state of the checkout: %w", err)
		}
		p := strings.TrimSpace(out)
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if entryExists(p) {
			return errGitBusy
		}
	}
	return nil
}

func (s *Service) ancestor(ctx context.Context, dir, old, young string) (bool, error) {
	_, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "merge-base", ReadOnly: true, Args: []string{"--is-ancestor", old, young}})
	if ge := (*git.Error)(nil); errors.As(err, &ge) && ge.ExitCode == 1 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("worktree: compare two commits: %w", err)
	}
	return true, nil
}

// CreateFrom adds a worktree for a copy of a session: on a branch of its own that starts
// where the snapshot was taken, with the files of the snapshot. from is the tree of the
// session that is copied.
func (s *Service) CreateFrom(ctx context.Context, p Project, sessionID, name string, from Tree, snapshot string) (Tree, error) {
	base, err := s.SnapshotBase(ctx, from.Dir, snapshot)
	if err != nil {
		return Tree{}, err
	}
	t, err := s.Create(ctx, p, sessionID, name, base)
	if err != nil {
		return Tree{}, err
	}
	if _, err := s.Apply(ctx, t.Dir, base, snapshot); err != nil {
		defer s.lock(p.ID)()
		s.discard(ctx, p.Dir, t.Dir, t.Branch, base)
		return Tree{}, err
	}
	// The copy is compared with, and lands on, what the original does.
	t.BaseBranch, t.BaseCommit = from.BaseBranch, from.BaseCommit
	return t, nil
}
