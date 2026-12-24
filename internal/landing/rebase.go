// The rebase of a session's branch, and how it is undone.
//
// Before the branch moves, its commit is written to the entry's detail. abort puts the branch
// back there from whatever an interrupted git left, and then forgets the commit, so that a
// later abort never takes newer work away.
package landing

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

var (
	errSessionBusy   = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The session is still working. Wait for it to finish."}
	errNoBranch      = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "This session has no branch of its own to land."}
	errRebaseRunning = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "A rebase is already in progress in this worktree."}
	errOtherBranch   = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The worktree is not on the session's branch."}
	errNothingToLand = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "This session has no changes to land."}
	errLocked        = &rpc.Error{Code: -32000, DataCode: "conflict", Message: "A git lock is left in this worktree, so the rebase cannot be undone yet."}
)

// processStart is when this process started, or close to it. A lock older than that was not
// taken by a git this daemon runs.
var processStart = time.Now()

// defaultLockQuiet is how long an old lock must stay unchanged before it is removed.
const defaultLockQuiet = 5 * time.Second

// rebaseState is what the rebase holds.
type rebaseState struct {
	lockQuiet time.Duration // zero: defaultLockQuiet
}

// Rebase puts the branch of l on top of the commit onto. With conflicts it returns the
// unmerged paths and leaves the rebase in progress. It does not change the state of l.
func (s *Service) Rebase(ctx context.Context, l Landing, onto string) (conflicts []string, err error) {
	cur, err := s.get(ctx, l.ID)
	if err != nil {
		return nil, err
	}
	v, err := s.cfg.Sessions.Get(ctx, cur.SessionID)
	if err != nil {
		return nil, err
	}
	if v.State == session.StateWorking || v.State == session.StateAwaitingApproval {
		return nil, errSessionBusy
	}
	if !v.Isolated || v.Branch == "" {
		return nil, errNoBranch
	}
	g, err := s.worktreeGit(v.Workdir)
	if err != nil {
		return nil, err
	}
	running, err := g.rebasing(ctx)
	if err != nil {
		return nil, err
	}
	if running {
		return nil, errRebaseRunning
	}
	ref, err := g.headRef(ctx)
	if err != nil {
		return nil, err
	}
	if ref != "refs/heads/"+v.Branch {
		return nil, errOtherBranch
	}
	changed, err := g.changed(ctx)
	if err != nil {
		return nil, err
	}
	if len(changed) > 0 {
		return nil, errDirty(len(changed))
	}
	before, err := g.commit(ctx, "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	target, err := g.commit(ctx, onto+"^{commit}")
	if err != nil {
		return nil, err
	}
	name, email, err := s.cfg.Git.Identity(ctx, v.MemberID)
	if err != nil {
		return nil, err
	}
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE landings SET detail = json_set(detail, '$.commit', ?) WHERE id = ?`,
		before, cur.ID); err != nil {
		return nil, fmt.Errorf("landing: save the commit of the branch: %w", err)
	}

	// The rebase keeps each commit's author, so Author only decides the committer. The flags
	// override what the repository's own configuration may say.
	_, rebaseErr := g.exec(ctx, git.Cmd{Sub: "rebase", Author: &git.Signature{Name: name, Email: email},
		Args: []string{"--merge", "--no-autostash", "--no-rebase-merges", "--no-update-refs", "--no-fork-point",
			"--no-verify", "--empty=drop", target}})
	if rebaseErr != nil {
		// A stopped landing is undone by whoever stopped it, or by the next start.
		if ctx.Err() != nil {
			return nil, rebaseErr
		}
		running, err := g.rebasing(ctx)
		if err == nil && running {
			files, err := g.unmerged(ctx)
			if err == nil && len(files) > 0 {
				return files, nil
			}
		}
		return nil, s.undone(ctx, cur, rebaseErr)
	}

	got, err := g.commit(ctx, "HEAD^{tree}")
	if err != nil {
		return nil, s.undone(ctx, cur, err)
	}
	want, err := g.commit(ctx, target+"^{tree}")
	if err != nil {
		return nil, s.undone(ctx, cur, err)
	}
	if got == want {
		return nil, s.undone(ctx, cur, errNothingToLand)
	}
	return nil, nil
}

// undone puts the branch back after a rebase that failed with cause, and returns cause.
func (s *Service) undone(ctx context.Context, l Landing, cause error) error {
	if ctx.Err() != nil {
		return cause
	}
	if err := s.abort(ctx, l); err != nil {
		s.cfg.Logger.Warn("a rebase was not undone", "landing_id", l.ID, "error", err)
	}
	return cause
}

func errDirty(n int) error {
	files := "files"
	if n == 1 {
		files = "file"
	}
	return &rpc.Error{Code: -32000, DataCode: "failed_precondition",
		Message: fmt.Sprintf("The worktree has %d uncommitted %s.", n, files)}
}

// abort ends the rebase of l and puts the branch back where it was. It does nothing when
// there is nothing to undo, so it can be called again.
func (s *Service) abort(ctx context.Context, l Landing) error {
	cur, err := s.get(ctx, l.ID)
	if err != nil {
		return err
	}
	v, err := s.cfg.Sessions.Get(ctx, cur.SessionID)
	if err != nil {
		return err
	}
	if !v.Isolated || v.Branch == "" {
		return nil
	}
	// Without its worktree there is no rebase left.
	if _, err := os.Stat(v.Workdir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	g, err := s.worktreeGit(v.Workdir)
	if err != nil {
		return err
	}
	unlocked, err := s.clearLocks(ctx, g, v.Branch)
	if err != nil {
		return err
	}
	running, err := g.rebasing(ctx)
	if err != nil {
		return err
	}
	if running {
		if _, abortErr := g.run(ctx, "rebase", "--abort"); abortErr != nil {
			if ctx.Err() != nil {
				return abortErr
			}
			// A state that was only half written cannot be read by git, only dropped.
			s.cfg.Logger.Warn("a rebase could not be aborted, so its state is dropped",
				"landing_id", cur.ID, "error", abortErr)
			if _, err := g.run(ctx, "rebase", "--quit"); err != nil {
				return err
			}
			if _, err := g.run(ctx, "checkout", "-f", v.Branch, "--"); err != nil {
				return err
			}
		}
	}

	saved := cur.Detail.Commit
	if saved == "" {
		return nil
	}
	branch := "refs/heads/" + v.Branch
	tip, err := g.commit(ctx, branch+"^{commit}")
	if err != nil {
		return err
	}
	ref, err := g.headRef(ctx)
	if err != nil {
		return err
	}
	// restore runs a command that overwrites the worktree, after what is not committed there
	// has been saved.
	restore := func(sub string, args ...string) error {
		if err := s.keepChanges(ctx, g, cur.ID, v.MemberID); err != nil {
			return err
		}
		_, err := g.run(ctx, sub, args...)
		return err
	}
	if tip != saved {
		s.cfg.Logger.Warn("the branch was not where the rebase started, so it is reset",
			"landing_id", cur.ID, "from", tip, "to", saved)
		if ref == branch {
			err = restore("reset", "--hard", saved, "--")
		} else {
			_, err = g.run(ctx, "update-ref", branch, saved, tip)
		}
		if err != nil {
			return err
		}
	}
	switch {
	case ref == "": // detached, with no rebase left to explain it
		if err := restore("checkout", "-f", v.Branch, "--"); err != nil {
			return err
		}
	case ref == branch && tip == saved && unlocked && !running:
		// A git that was killed while it moved the worktree leaves its lock and half the
		// files, with the branch not yet moved.
		changed, err := g.changed(ctx)
		if err != nil {
			return err
		}
		if len(changed) > 0 {
			if err := restore("reset", "--hard", saved, "--"); err != nil {
				return err
			}
		}
	}

	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE landings SET detail = json_remove(detail, '$.commit') WHERE id = ?`,
		cur.ID); err != nil {
		return fmt.Errorf("landing: forget the commit of the branch: %w", err)
	}
	return nil
}

// keepChanges makes a commit of the uncommitted changes to tracked files, without touching
// the worktree or the stash list, and logs its id so that they can be got back.
func (s *Service) keepChanges(ctx context.Context, g worktreeGit, landingID, memberID string) error {
	name, email, err := s.cfg.Git.Identity(ctx, memberID)
	if err != nil {
		return err
	}
	res, err := g.exec(ctx, git.Cmd{Sub: "stash", Args: []string{"create"},
		Author: &git.Signature{Name: name, Email: email}})
	if err != nil {
		return err
	}
	if kept := strings.TrimSpace(string(res.Stdout)); kept != "" {
		s.cfg.Logger.Warn("uncommitted changes were saved before the worktree was restored",
			"landing_id", landingID, "commit", kept)
	}
	return nil
}

// clearLocks removes the locks that an earlier process left on the worktree and its branch,
// and reports whether there were any. A lock that may belong to a running git is left, and
// gives errLocked.
func (s *Service) clearLocks(ctx context.Context, g worktreeGit, branch string) (bool, error) {
	type lock struct {
		path string
		info fs.FileInfo
	}
	var old []lock
	for _, name := range []string{"index.lock", "HEAD.lock", "ORIG_HEAD.lock", "REBASE_HEAD.lock", "AUTO_MERGE.lock",
		"refs/heads/" + branch + ".lock"} {
		p, err := g.gitPath(ctx, name)
		if err != nil {
			return false, err
		}
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("landing: look for a git lock: %w", err)
		}
		if !info.ModTime().Before(processStart) {
			return false, errLocked
		}
		old = append(old, lock{p, info})
	}
	if len(old) == 0 {
		return false, nil
	}
	quiet := s.lockQuiet
	if quiet == 0 {
		quiet = defaultLockQuiet
	}
	// Real time, as the files' own times are.
	timer := time.NewTimer(quiet)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	for _, l := range old {
		now, err := os.Lstat(l.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("landing: look for a git lock: %w", err)
		}
		if !os.SameFile(now, l.info) || now.Size() != l.info.Size() || !now.ModTime().Equal(l.info.ModTime()) {
			return false, errLocked
		}
		if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("landing: remove a git lock: %w", err)
		}
		s.cfg.Logger.Warn("a git lock of an earlier run was removed", "lock", filepath.Base(l.path))
	}
	return true, nil
}

// gitPath is where the worktree keeps the file name of its git folder.
func (g worktreeGit) gitPath(ctx context.Context, name string) (string, error) {
	p, err := g.run(ctx, "rev-parse", "--git-path", name)
	if err != nil {
		return "", err
	}
	p = filepath.FromSlash(strings.TrimRight(p, "\r\n"))
	if !filepath.IsAbs(p) {
		p = filepath.Join(g.dir, p)
	}
	return p, nil
}

// commit is the object id that rev names.
func (g worktreeGit) commit(ctx context.Context, rev string) (string, error) {
	out, err := g.run(ctx, "rev-parse", "--verify", rev)
	return strings.TrimSpace(out), err
}

// headRef is the branch HEAD is on, as a full ref, and "" when HEAD is detached.
func (g worktreeGit) headRef(ctx context.Context) (string, error) {
	out, err := g.run(ctx, "symbolic-ref", "-q", "HEAD")
	if failed, ok := errors.AsType[*git.Error](err); ok && failed.ExitCode == 1 {
		return "", nil
	}
	return strings.TrimSpace(out), err
}

// changed lists what git status shows, untracked files included, one entry per file.
func (g worktreeGit) changed(ctx context.Context) ([]string, error) {
	return g.names(ctx, "status", "--porcelain", "-z", "--untracked-files=all", "--no-renames")
}
