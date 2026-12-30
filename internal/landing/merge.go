// The default branch: brought up to date before the rebase and moved forward afterwards.
//
// The branch only ever moves to a descendant of itself. The one exception is taking back a
// move of our own that was not pushed, which names the commit the branch is expected to be
// at, so a commit that someone added meanwhile is never dropped. Nothing here forces.
package landing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	// mergeAttempts is how often one entry is moved and pushed before it needs its member.
	mergeAttempts = 3
	// maxRemoteSaid is how many characters of the remote's own words a reason carries.
	maxRemoteSaid = 4096

	mergeRemote = "origin"

	reasonMainDirty   = "main_checkout_dirty"
	reasonMainMoved   = "The default branch kept moving while this session's work was checked."
	reasonBranchMoved = "The session kept committing while its work was landing."
	reasonMainKept    = "The push failed and the default branch could not be put back, so it still holds this session's commits, which are not pushed."
)

var (
	errNoDefaultBranch = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "This project has no default branch."}
	errDefaultInUse    = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "A session's worktree is using the default branch."}
	errNotStopped      = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "This landing is not waiting for the main checkout."}
)

// mergeState is what moving the default branch holds.
type mergeState struct {
	mergeMu      sync.Mutex
	moveFailures map[string]mergeCount // by landing: how often its move did not last
	checked      map[string]string     // by landing: the commit that passed the checks
}

// mergeCount counts the failed moves of one entry. attempts is the entry's own count, so that
// an entry that is retried starts again.
type mergeCount struct{ attempts, n int }

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{s.stashAndContinue}
}

// mergeRepo is the main checkout of one entry's project, with the sign-in of its session's
// member.
type mergeRepo struct {
	dir          string
	branch, work string // the default branch and the session's branch
	memberID     string
	runner       *git.Runner
}

// mainCheckout reads what the server's own records say about l.
func (s *Service) mainCheckout(ctx context.Context, l Landing) (mergeRepo, error) {
	v, err := s.cfg.Sessions.Get(ctx, l.SessionID)
	if err != nil {
		return mergeRepo{}, err
	}
	r := mergeRepo{work: v.Branch, memberID: v.MemberID}
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT path, default_branch FROM projects WHERE id = ?`, l.ProjectID).
		Scan(&r.dir, &r.branch); err != nil {
		return mergeRepo{}, fmt.Errorf("landing: read the project: %w", err)
	}
	if r.branch == "" {
		return mergeRepo{}, errNoDefaultBranch
	}
	if r.runner, err = s.cfg.Git.Runner(ctx, r.memberID); err != nil {
		return mergeRepo{}, err
	}
	return r, nil
}

func (r mergeRepo) run(ctx context.Context, sub string, args ...string) (git.Result, error) {
	return r.runner.Run(ctx, git.Cmd{Dir: r.dir, Sub: sub, Args: args})
}

func (r mergeRepo) ref() string { return "refs/heads/" + r.branch }

func (r mergeRepo) commit(ctx context.Context, ref string) (string, error) {
	return r.runner.RevParse(ctx, r.dir, "--verify", ref+"^{commit}")
}

// onDefault reports whether the main checkout has the default branch checked out.
func (r mergeRepo) onDefault(ctx context.Context) (bool, error) {
	head, err := r.runner.SymbolicRef(ctx, r.dir)
	if _, detached := errors.AsType[*git.Error](err); detached {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return head == r.branch, nil
}

// field is one for-each-ref field of the default branch.
func (r mergeRepo) field(ctx context.Context, format string) (string, error) {
	res, err := r.run(ctx, "for-each-ref", "--format="+format, r.ref())
	return strings.TrimSpace(string(res.Stdout)), err
}

func (r mergeRepo) hasRemote(ctx context.Context) (bool, error) {
	res, err := r.run(ctx, "remote")
	if err != nil {
		return false, err
	}
	return slices.Contains(strings.Fields(string(res.Stdout)), mergeRemote), nil
}

// inspect reports whether the main checkout has the default branch checked out, and whether
// that keeps it from being moved. The default branch in another worktree is refused, because
// moving it would leave that worktree's files behind.
func (s *Service) inspect(ctx context.Context, r mergeRepo) (onMain, dirty bool, err error) {
	if onMain, err = r.onDefault(ctx); err != nil {
		return false, false, err
	}
	if !onMain {
		tree, err := r.field(ctx, "%(worktreepath)")
		if err != nil {
			return false, false, err
		}
		if tree != "" {
			return false, false, errDefaultInUse
		}
		return false, false, nil
	}
	clean, err := s.cfg.Git.Clean(ctx, r.dir)
	return true, !clean, err
}

// halt undoes the rebase of l and moves it to needs_attention. An entry that something else
// has moved is left alone. It does not wait for a failed undo, because its callers hold the
// project's git lock: the worker tries again.
func (s *Service) halt(ctx context.Context, l Landing, d Detail) (step, error) {
	s.forget(l.ID)
	d.Files = l.Detail.Files
	_ = s.leave(context.WithoutCancel(ctx), l, StateNeedsAttention, d) // logged and tried again there
	return stop, nil
}

func (s *Service) haltDirty(ctx context.Context, l Landing) (step, error) {
	return s.halt(ctx, l, Detail{Dirty: true, Reason: reasonMainDirty})
}

// again sends an entry back to the rebase, and halts it with reason after the last attempt.
func (s *Service) again(ctx context.Context, l Landing, reason string) (step, error) {
	s.mergeMu.Lock()
	c := s.moveFailures[l.ID]
	if c.attempts != l.Attempts {
		c = mergeCount{attempts: l.Attempts}
	}
	c.n++
	if s.moveFailures == nil {
		s.moveFailures = map[string]mergeCount{}
	}
	s.moveFailures[l.ID] = c
	s.mergeMu.Unlock()
	if c.n >= mergeAttempts {
		return s.halt(ctx, l, Detail{Reason: reason})
	}
	err := s.move(context.WithoutCancel(ctx), l.ID, l.State, StateRebasing, l.Detail)
	if err != nil && !errors.Is(err, errMoved) {
		return stop, err
	}
	return stop, nil
}

func (s *Service) forget(landingID string) {
	s.mergeMu.Lock()
	defer s.mergeMu.Unlock()
	delete(s.moveFailures, landingID)
	delete(s.checked, landingID)
}

// prepare brings the default branch of l's project up to date.
func (s *Service) prepare(ctx context.Context, l Landing) (step, error) {
	r, err := s.mainCheckout(ctx, l)
	if err != nil {
		return stop, err
	}
	defer s.cfg.Git.Lock(l.ProjectID)()

	_, dirty, err := s.inspect(ctx, r)
	if err != nil {
		return stop, err
	}
	if dirty {
		return s.haltDirty(ctx, l)
	}
	// Commits that only the default branch has are no error: they are pushed with the landing.
	err = s.cfg.Git.FastForward(gitops.WithMember(ctx, r.memberID),
		gitops.Root{ProjectID: l.ProjectID, Dir: r.dir, Main: true}, r.branch)
	if diverged, ok := errors.AsType[*gitops.DivergedError](err); ok {
		return s.halt(ctx, l, Detail{Reason: diverged.Error()})
	}
	if err != nil {
		return stop, err
	}
	return next, nil
}

// finish moves the default branch forward to the branch of l and pushes it.
func (s *Service) finish(ctx context.Context, l Landing) (step, error) {
	r, err := s.mainCheckout(ctx, l)
	if err != nil {
		return stop, err
	}
	if r.work == "" || r.work == r.branch {
		return stop, errNothingToLand
	}
	defer s.cfg.Git.Lock(l.ProjectID)()

	onMain, dirty, err := s.inspect(ctx, r)
	if err != nil {
		return stop, err
	}
	if dirty {
		return s.haltDirty(ctx, l)
	}
	// Read before the move, so that the landed work does not decide about its own push.
	push := project.LoadSettings(r.dir, s.cfg.Logger).PushOnLand
	if push {
		if push, err = r.hasRemote(ctx); err != nil {
			return stop, err
		}
	}
	var dest string
	if push {
		upstream, err := r.field(ctx, "%(upstream)")
		if err != nil {
			return stop, err
		}
		name, ok := strings.CutPrefix(upstream, "refs/remotes/"+mergeRemote+"/")
		if !ok {
			name = r.branch
		}
		dest = "refs/heads/" + name
	}

	old, err := r.commit(ctx, r.ref())
	if err != nil {
		return stop, err
	}
	tip, err := r.commit(ctx, "refs/heads/"+r.work)
	if err != nil {
		return stop, err
	}
	// Only the commit that was checked lands. Work that came since is rebased and checked too.
	s.mergeMu.Lock()
	checked := s.checked[l.ID]
	s.mergeMu.Unlock()
	if checked != "" && checked != tip {
		return s.again(ctx, l, reasonBranchMoved)
	}
	_, err = r.run(ctx, "merge-base", "--is-ancestor", old, tip)
	if gitErr, ok := errors.AsType[*git.Error](err); ok && gitErr.ExitCode == 1 {
		// Someone committed to the default branch: rebase and check once more.
		return s.again(ctx, l, reasonMainMoved)
	}
	if err != nil {
		return stop, err
	}

	var res git.Result
	if onMain {
		res, err = r.run(ctx, "merge", "--ff-only", "--no-overwrite-ignore", "--no-autostash", tip)
	} else {
		res, err = r.run(ctx, "update-ref", r.ref(), tip, old)
	}
	if err != nil {
		return stop, mergeRefusal("The default branch could not be moved", res, err)
	}
	if !push {
		s.forget(l.ID)
		return next, nil
	}

	// The commit and not the branch, so that nothing added meanwhile is pushed unchecked.
	res, err = r.run(ctx, "push", "--porcelain", "--no-follow-tags", "--no-recurse-submodules", "--no-signed",
		mergeRemote, tip+":"+dest)
	if err == nil {
		s.forget(l.ID)
		return next, nil
	}
	// A push that was stopped is taken back too.
	if undoErr := r.putBack(context.WithoutCancel(ctx), old, tip); undoErr != nil {
		s.cfg.Logger.Error("the default branch was not put back", "landing", l.ID, "error", undoErr)
		return s.halt(ctx, l, Detail{Reason: reasonMainKept})
	}
	if ctx.Err() != nil {
		return stop, ctx.Err()
	}
	if said := rejection(res); said != "" {
		return s.again(ctx, l, said)
	}
	return stop, mergeRefusal("The push failed", res, err)
}

// putBack takes back the move of the default branch from old to tip. It changes nothing when
// the branch is no longer at tip, or when a file in the main checkout that would have to
// change has local changes.
func (r mergeRepo) putBack(ctx context.Context, old, tip string) error {
	onMain, err := r.onDefault(ctx)
	if err != nil {
		return err
	}
	if onMain {
		if _, err := r.run(ctx, "read-tree", "-n", "-m", "-u", tip, old); err != nil {
			return err
		}
	}
	// The expected value makes git refuse when someone has committed on top.
	if _, err := r.run(ctx, "update-ref", r.ref(), old, tip); err != nil {
		return err
	}
	if onMain {
		if _, err := r.run(ctx, "read-tree", "-m", "-u", tip, old); err != nil {
			return err
		}
	}
	return nil
}

// rejection is what the remote answered when it refused the push, and "" when git did not get
// as far as asking it.
func rejection(res git.Result) string {
	var summary string
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		if f := strings.Split(line, "\t"); len(f) == 3 && f[0] == "!" {
			summary = strings.TrimSpace(f[2])
			break
		}
	}
	if summary == "" {
		return ""
	}
	message := []string{"The remote rejected the push: " + summary}
	for _, line := range strings.FieldsFunc(string(res.Stderr), func(c rune) bool { return c == '\n' || c == '\r' }) {
		if said, ok := strings.CutPrefix(line, "remote:"); ok && strings.TrimSpace(said) != "" {
			message = append(message, strings.TrimSpace(said))
		}
	}
	out := []rune(git.StripCredentials(strings.ToValidUTF8(strings.Join(message, "\n"), "\uFFFD")))
	if len(out) > maxRemoteSaid {
		out = out[:maxRemoteSaid]
	}
	return string(out)
}

// mergeRefusal turns a failed git command into an error whose message the member may read. A
// command that did not run keeps its own error.
func mergeRefusal(what string, res git.Result, err error) error {
	gitErr, ok := errors.AsType[*git.Error](err)
	if !ok {
		return err
	}
	return &rpc.Error{Code: -32000, DataCode: "failed_precondition",
		Message: what + ": " + git.StripCredentials(gitErr.Error())}
}

// stashAndContinue serves landing.continue: it stashes what is uncommitted in the main
// checkout and puts the entry back at the front of the queue. The stash is kept; nothing
// ever applies or drops it. Only the session's member may ask for this.
func (s *Service) stashAndContinue(ctx context.Context, l Landing, memberID string) (Landing, error) {
	r, err := s.mainCheckout(ctx, l)
	if err != nil {
		return Landing{}, err
	}
	if memberID != r.memberID {
		return Landing{}, errNotOwner
	}
	defer s.cfg.Git.Lock(l.ProjectID)()

	// Read again under the lock, so that two calls do not both stash.
	l, err = s.get(ctx, l.ID)
	if err != nil {
		return Landing{}, err
	}
	if l.State != StateNeedsAttention || !l.Detail.Dirty {
		return Landing{}, errNotStopped
	}
	_, dirty, err := s.inspect(ctx, r)
	if err != nil {
		return Landing{}, err
	}
	detail := Detail{Files: l.Detail.Files}
	// A checkout that is clean by now, or on another branch, has nothing to stash.
	if dirty {
		name, email, err := s.cfg.Git.Identity(ctx, r.memberID)
		if err != nil {
			return Landing{}, err
		}
		message := "landing " + l.ID
		res, err := r.runner.Run(ctx, git.Cmd{Dir: r.dir, Sub: "stash",
			Args:   []string{"push", "--include-untracked", "-m", message},
			Author: &git.Signature{Name: name, Email: email}})
		if err != nil {
			return Landing{}, mergeRefusal("The changes could not be stashed", res, err)
		}
		detail.Reason = fmt.Sprintf("The uncommitted changes of the main checkout are in the git stash named %q. They are not put back.", message)
	}
	// The changes are stashed by now, so the entry goes on even when the caller has given up.
	ctx = context.WithoutCancel(ctx)
	if err := s.moveFirst(ctx, l.ID, StateNeedsAttention, detail); err != nil {
		return Landing{}, err
	}
	return s.get(ctx, l.ID)
}
