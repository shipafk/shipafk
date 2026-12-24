// Updating the branch of a pull request: the fetch and the push of internal/landing's update.
// The push here is the only one that rewrites a branch on the remote. It names the commit the
// remote had at the fetch, so that it never replaces what was pushed since.
package github

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/landing"
)

const (
	updateRemote   = "origin"
	updateTracking = "refs/remotes/" + updateRemote + "/"
)

var (
	errUpdateNotSession = ghError("failed_precondition", "Only branches made by a session can be updated here.")
	errUpdateNotYours   = ghError("permission_denied", "Only the member of this session can update this branch.")
	errUpdatePushedTo   = ghError("conflict", "Someone pushed to this branch.")
	errUpdateGone       = ghError("failed_precondition", "The base branch or this branch is no longer on the remote.")
	errUpdateNoLease    = ghError("failed_precondition", "What the remote has for this branch is not known, so nothing was pushed.")
)

var _ landing.Updater = prMode{}

// updateTarget is what the server's own records say about the branch of an entry.
type updateTarget struct {
	dir, base        string // the main checkout and the default branch
	memberID, branch string // of the session
}

// ref is the full name of the session's branch.
func (t updateTarget) ref() string { return "refs/heads/" + t.branch }

// updateBranchOf reads the branch of the entry landingID and refuses one that no session made.
func (s *Service) updateBranchOf(ctx context.Context, landingID string) (updateTarget, error) {
	if s.cfg.DB == nil {
		return updateTarget{}, errors.New("github: no database")
	}
	var t updateTarget
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT p.path, p.default_branch, s.member_id, COALESCE(s.branch, '')
		FROM landings l JOIN sessions s ON s.id = l.session_id JOIN projects p ON p.id = l.project_id
		WHERE l.id = ?`, landingID).Scan(&t.dir, &t.base, &t.memberID, &t.branch)
	if errors.Is(err, sql.ErrNoRows) {
		return updateTarget{}, errUpdateNotSession
	}
	if err != nil {
		return updateTarget{}, fmt.Errorf("github: the branch of a pull request: %w", err)
	}
	if !strings.HasPrefix(t.branch, brand.BranchPrefix) || t.branch == t.base {
		return updateTarget{}, errUpdateNotSession
	}
	return t, nil
}

// UpdateBranch rebases the branch of a session's pull request on the newest base.
func (s *Service) UpdateBranch(ctx context.Context, memberID, projectID string, number int) (landing.Landing, error) {
	if number < 1 {
		return landing.Landing{}, errPullNumber
	}
	if s.cfg.DB == nil || s.cfg.Landing == nil {
		return landing.Landing{}, errNotBuilt
	}
	// An open entry comes before an older one with the same number.
	var id string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT id FROM landings WHERE project_id = ? AND pr_number = ? AND mode = ?
		ORDER BY state = 'pr_open' DESC, created_at DESC, id DESC LIMIT 1`, projectID, number, ModeName).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return landing.Landing{}, errUpdateNotSession
	}
	if err != nil {
		return landing.Landing{}, fmt.Errorf("github: find the landing of a pull request: %w", err)
	}
	t, err := s.updateBranchOf(ctx, id)
	if err != nil {
		return landing.Landing{}, err
	}
	if memberID == "" || t.memberID != memberID {
		return landing.Landing{}, errUpdateNotYours
	}
	if err := s.Connected(ctx, memberID); err != nil {
		return landing.Landing{}, err
	}
	return s.cfg.Landing.Update(ctx, id)
}

// Onto fetches from the remote and returns the commit of the base and the commit of the
// session's branch there. It moves no local branch and does not look at the main checkout's
// files.
//
// The lease of the push does not protect what someone else pushed before this fetch, so the
// remote's commit has to be one that the local branch has, or has had.
func (m prMode) Onto(ctx context.Context, l landing.Landing) (onto, remote string, err error) {
	t, err := m.s.updateBranchOf(ctx, l.ID)
	if err != nil {
		return "", "", err
	}
	runner, err := m.s.cfg.Git.Runner(ctx, t.memberID)
	if err != nil {
		return "", "", err
	}
	defer m.s.cfg.Git.Lock(l.ProjectID)()
	run := func(sub string, args ...string) (git.Result, error) {
		return runner.Run(ctx, git.Cmd{Dir: t.dir, Sub: sub, Args: args})
	}

	if _, err := run("fetch", "--prune", "--no-tags", "--no-prune-tags", "--no-recurse-submodules", updateRemote); err != nil {
		return "", "", updateGitRefusal("The remote could not be fetched", err)
	}
	commit := func(ref string) (string, error) {
		id, err := runner.RevParse(ctx, t.dir, "--verify", "--quiet", ref+"^{commit}")
		if gitErr, ok := errors.AsType[*git.Error](err); ok && gitErr.ExitCode == 1 {
			return "", errUpdateGone
		}
		return id, err
	}
	if onto, err = commit(updateTracking + t.base); err != nil {
		return "", "", err
	}
	if remote, err = commit(updateTracking + t.branch); err != nil {
		return "", "", err
	}

	_, err = run("merge-base", "--is-ancestor", remote, t.ref())
	if err == nil {
		return onto, remote, nil
	}
	if gitErr, ok := errors.AsType[*git.Error](err); !ok || gitErr.ExitCode != 1 {
		return "", "", updateGitRefusal("The branch could not be compared with the remote", err)
	}
	// An earlier push of ours that a restart undid locally is still in the reflog.
	res, err := run("reflog", "show", "--format=%H", t.ref(), "--")
	if err != nil {
		return "", "", updateGitRefusal("The history of the branch could not be read", err)
	}
	if !slices.Contains(strings.Fields(string(res.Stdout)), remote) {
		return "", "", errUpdatePushedTo
	}
	return onto, remote, nil
}

// Publish replaces the remote's branch with the local one, only while the remote still has
// the commit of the fetch.
func (m prMode) Publish(ctx context.Context, l landing.Landing) error {
	if l.Detail.Remote == "" {
		return errUpdateNoLease
	}
	t, err := m.s.updateBranchOf(ctx, l.ID)
	if err != nil {
		return err
	}
	runner, err := m.s.cfg.Git.Runner(ctx, t.memberID)
	if err != nil {
		return err
	}
	local, err := runner.RevParse(ctx, t.dir, "--verify", t.ref()+"^{commit}")
	if err != nil {
		return updateGitRefusal("The branch could not be read", err)
	}
	res, err := runner.Run(ctx, git.Cmd{Dir: t.dir, Sub: "push", Args: []string{
		"--porcelain", "--no-follow-tags", "--no-recurse-submodules", "--no-signed",
		"--force-with-lease=" + t.ref() + ":" + l.Detail.Remote,
		updateRemote, local + ":" + t.ref()}})
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return err
	}
	return updatePushRefusal(res, err)
}

// updatePushRefusal names why the push failed: someone else's push, or else the remote's own
// words.
func updatePushRefusal(res git.Result, err error) error {
	var summary string
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		if f := strings.Split(line, "\t"); len(f) == 3 && f[0] == "!" {
			summary = strings.TrimSpace(f[2])
			break
		}
	}
	if summary == "" {
		return updateGitRefusal("The branch could not be pushed", err)
	}
	// The second is a remote whose branch moved while it was taking the push.
	if strings.Contains(summary, "(stale info)") || strings.Contains(summary+string(res.Stderr), "but expected") {
		return errUpdatePushedTo
	}
	message := []string{"The remote rejected the push: " + summary}
	for _, line := range strings.FieldsFunc(string(res.Stderr), func(c rune) bool { return c == '\n' || c == '\r' }) {
		if said, ok := strings.CutPrefix(line, "remote:"); ok && strings.TrimSpace(said) != "" {
			message = append(message, strings.TrimSpace(said))
		}
	}
	return refused(clean(git.StripCredentials(strings.Join(message, "\n"))))
}

// updateGitRefusal turns a failed git command into an error whose message the member may
// read. A command that did not run keeps its own error.
func updateGitRefusal(what string, err error) error {
	gitErr, ok := errors.AsType[*git.Error](err)
	if !ok {
		return err
	}
	return refused(what + ": " + clean(git.StripCredentials(gitErr.Error())))
}
