package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
)

// remoteName is the one remote that fetch, pull, push and FastForward talk to.
const remoteName = "origin"

// maxRemoteMessage is how many characters of the remote's own words a rejection carries.
const maxRemoteMessage = 4096

var (
	errRemoteParams   = changeError("invalid_argument", "The parameters are not valid for this method.")
	errRemoteBusy     = changeError("conflict", "A fetch, pull or push is already running for this checkout.")
	errRemoteStopping = changeError("unavailable", "The server is stopping.")
	errNoRemote       = changeError("failed_precondition", "This project has no remote named origin.")
	errRemoteDetached = changeError("failed_precondition", "The head is detached, so check out a branch first.")
	errPullNotMain    = changeError("failed_precondition", "Pull works only in the main checkout.")
	errNoUpstream     = changeError("failed_precondition", "This branch does not follow a branch on the remote, so there is nothing to pull.")
	errUpstreamGone   = changeError("failed_precondition", "The branch on the remote that this branch follows no longer exists.")
	errBranchMoved    = changeError("conflict", "The checkout changed to another branch, so nothing was pulled.")
	errOverwrite      = changeError("failed_precondition", "Git would have overwritten files that it does not track, so nothing was changed; move them away first.")
	errNoCommitToPush = changeError("failed_precondition", "There is no commit to push yet.")
	errPushBehind     = changeError("failed_precondition", "The remote has commits that your branch does not have, so nothing was pushed.")
	errNoBranch       = changeError("not_found", "This branch does not exist.")

	errRemoteSignIn    = changeError("failed_precondition", "You are not signed in to the remote, so connect GitHub or check the server's access to it.")
	errRemoteForbidden = changeError("permission_denied", "Your sign-in does not have permission to do this on the remote.")
	errRemoteNotFound  = changeError("not_found", "The remote repository was not found, or your sign-in has no access to it.")
	errRemoteNetwork   = changeError("unavailable", "The remote could not be reached, so check the server's network and try again.")
	errRemoteDisk      = changeError("resource_exhausted", "The server's disk is full.")
	errRemoteTimeout   = changeError("unavailable", "The remote took too long, so git was stopped.")
	errRemoteRun       = changeError("unavailable", "Git could not be run on the server.")
)

// DivergedError says that a branch and the remote each have commits the other lacks, so the
// branch cannot be moved only forward. It unwraps to the failed_precondition *rpc.Error.
type DivergedError struct {
	Ahead  int // commits only on the branch
	Behind int // commits only on the remote
}

func (e *DivergedError) Error() string {
	return fmt.Sprintf("Your branch and the remote have both moved on. Commits only on your branch: %d. Commits only on the remote: %d.",
		e.Ahead, e.Behind)
}

// Unwrap gives the error its data code.
func (e *DivergedError) Unwrap() error { return changeError("failed_precondition", e.Error()) }

// remoteKey names one project root: the main checkout of a project, or one worktree.
type remoteKey struct {
	s              *Service
	projectID, dir string // dir is "" for the main checkout
}

// remoteBusy holds the project roots that have a remote job running.
var remoteBusy sync.Map

// startRemote runs fn as the one remote job of the checkout r and answers its id.
func (s *Service) startRemote(memberID string, r Root, fn func(context.Context, func(job.Update)) error) (any, error) {
	key := remoteKey{s: s, projectID: r.ProjectID}
	if !r.Main {
		key.dir = r.Dir
	}
	if _, busy := remoteBusy.LoadOrStore(key, struct{}{}); busy {
		return nil, errRemoteBusy
	}
	jobID, err := s.cfg.Jobs.Start(memberID, func(ctx context.Context, report func(job.Update)) error {
		defer remoteBusy.Delete(key) // before the final event is sent
		if err := fn(ctx, report); err != nil {
			return err
		}
		report(job.Update{Phase: "Done"})
		return nil
	})
	if err != nil {
		remoteBusy.Delete(key)
		return nil, errRemoteStopping
	}
	return map[string]string{"job_id": jobID}, nil
}

// remoteRequest is what every remote method has checked before its job starts.
type remoteRequest struct {
	root     Root
	memberID string
	runner   *git.Runner // carries the member's sign-in
}

func (s *Service) remoteBegin(ctx context.Context, req *rpc.Request) (remoteRequest, error) {
	var p struct {
		ProjectID string `json:"project_id"`
		Root      string `json:"root"`
	}
	caller, ok := req.Principal.(rpc.Caller)
	if !ok || json.Unmarshal(req.Params, &p) != nil {
		return remoteRequest{}, errRemoteParams
	}
	root, err := s.Resolve(ctx, p.ProjectID, p.Root)
	if err != nil {
		return remoteRequest{}, err
	}
	has, err := s.hasRemote(ctx, root.Dir)
	if err != nil {
		return remoteRequest{}, err
	}
	if !has {
		return remoteRequest{}, errNoRemote
	}
	runner, err := s.Runner(ctx, caller.MemberID())
	if err != nil {
		return remoteRequest{}, err
	}
	return remoteRequest{root: root, memberID: caller.MemberID(), runner: runner}, nil
}

// fetch serves git.fetch.
func (s *Service) fetch(ctx context.Context, req *rpc.Request) (any, error) {
	q, err := s.remoteBegin(ctx, req)
	if err != nil {
		return nil, err
	}
	return s.startRemote(q.memberID, q.root, func(ctx context.Context, report func(job.Update)) error {
		report(job.Update{Phase: "Fetching"})
		return s.fetchOrigin(ctx, q.runner, q.root.Dir)
	})
}

// pull serves git.pull.
func (s *Service) pull(ctx context.Context, req *rpc.Request) (any, error) {
	q, err := s.remoteBegin(ctx, req)
	if err != nil {
		return nil, err
	}
	if !q.root.Main {
		return nil, errPullNotMain
	}
	dir := q.root.Dir
	branch, err := s.currentBranch(ctx, dir)
	if err != nil {
		return nil, err
	}
	upstream, err := s.upstream(ctx, dir, branch)
	if err != nil {
		return nil, err
	}
	if upstream == "" {
		return nil, errNoUpstream
	}
	if err := s.requireClean(ctx, dir); err != nil {
		return nil, err
	}
	return s.startRemote(q.memberID, q.root, func(ctx context.Context, report func(job.Update)) error {
		report(job.Update{Phase: "Fetching"})
		if err := s.fetchOrigin(ctx, q.runner, dir); err != nil {
			return err
		}
		report(job.Update{Phase: "Updating"})
		return s.pullMerge(ctx, q.root, branch)
	})
}

// pullMerge moves the checked-out branch forward to its upstream. It holds the project's lock
// and checks again what may have changed during the fetch.
func (s *Service) pullMerge(ctx context.Context, r Root, branch string) error {
	defer s.Lock(r.ProjectID)()

	now, err := s.currentBranch(ctx, r.Dir)
	if err != nil {
		return err
	}
	if now != branch {
		return errBranchMoved
	}
	if err := s.requireClean(ctx, r.Dir); err != nil {
		return err
	}
	upstream, err := s.upstream(ctx, r.Dir, branch)
	if err != nil {
		return err
	}
	if upstream == "" {
		return errNoUpstream
	}
	exists, err := s.refExists(ctx, r.Dir, upstream)
	if err != nil {
		return err
	}
	if !exists {
		return errUpstreamGone
	}
	head, err := s.headCommit(ctx, r.Dir)
	if err != nil {
		return err
	}
	if head != "" { // before the first commit there is nothing to diverge
		ahead, behind, err := s.aheadBehind(ctx, r.Dir, "HEAD", upstream)
		if err != nil {
			return err
		}
		if ahead > 0 && behind > 0 {
			return &DivergedError{Ahead: ahead, Behind: behind}
		}
	}
	return s.mergeForward(ctx, r.Dir, "@{upstream}")
}

// mergeForward moves the checked-out branch of dir forward to target, or changes nothing.
func (s *Service) mergeForward(ctx context.Context, dir, target string) error {
	res, err := s.git.Run(ctx, git.Cmd{Dir: dir, Sub: "merge",
		Args: []string{"--ff-only", "--no-overwrite-ignore", "--no-autostash", target}})
	if err == nil {
		return nil
	}
	if strings.Contains(string(res.Stderr), "would be overwritten") {
		return errOverwrite
	}
	return s.remoteFailure(res, err)
}

// push serves git.push.
func (s *Service) push(ctx context.Context, req *rpc.Request) (any, error) {
	q, err := s.remoteBegin(ctx, req)
	if err != nil {
		return nil, err
	}
	dir := q.root.Dir
	branch, err := s.currentBranch(ctx, dir)
	if err != nil {
		return nil, err
	}
	head, err := s.headCommit(ctx, dir)
	if err != nil {
		return nil, err
	}
	if head == "" {
		return nil, errNoCommitToPush
	}
	upstream, err := s.upstream(ctx, dir, branch)
	if err != nil {
		return nil, err
	}
	args := []string{"--porcelain", "--no-follow-tags", "--no-recurse-submodules", "--no-signed"}
	if upstream == "" {
		args = append(args, "-u")
	}
	// Full ref names: a branch name that starts with '+' must not turn the refspec into one
	// that overwrites, and a tag of the same name must not be picked.
	ref := headsPrefix + branch
	args = append(args, remoteName, ref+":"+ref)
	return s.startRemote(q.memberID, q.root, func(ctx context.Context, report func(job.Update)) error {
		report(job.Update{Phase: "Pushing"})
		res, err := q.runner.Run(ctx, git.Cmd{Dir: dir, Sub: "push", Args: args})
		if err != nil {
			return s.pushFailure(res, err)
		}
		return nil
	})
}

// memberKey is the context key of the member that WithMember set.
type memberKey struct{}

// WithMember returns a context with which FastForward fetches with that member's sign-in.
// The id comes from the server's own records (the session's member), never from RPC params.
func WithMember(ctx context.Context, memberID string) context.Context {
	return context.WithValue(ctx, memberKey{}, memberID)
}

// fetchRunner is the runner of FastForward's fetch: that of the member set by WithMember, or
// else the one without a sign-in. A member who is set never falls back to the latter.
func (s *Service) fetchRunner(ctx context.Context) (*git.Runner, error) {
	memberID, set := ctx.Value(memberKey{}).(string)
	switch {
	case !set:
		return s.git, nil
	case memberID == "":
		return nil, errRemoteSignIn
	}
	return s.Runner(ctx, memberID)
}

// FastForward fetches and then moves branch of the main checkout r only forward, to the
// branch of origin that it follows, or else the one of the same name. The caller holds
// Lock(r.ProjectID).
//
// A branch that the remote does not have, or a project without origin, leaves nothing to
// follow and is no error; neither is a branch that is only ahead. A branch that has diverged
// gives a *DivergedError. The fetch uses the sign-in of the member set by WithMember; without
// one it uses only the server's own access to the remote.
func (s *Service) FastForward(ctx context.Context, r Root, branch string) error {
	if !r.Main {
		return errPullNotMain
	}
	local, err := s.localBranches(ctx, r.Dir)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(local, func(b localBranch) bool { return b.Name == branch })
	if i < 0 {
		return errNoBranch
	}
	has, err := s.hasRemote(ctx, r.Dir)
	if err != nil || !has {
		return err
	}
	runner, err := s.fetchRunner(ctx)
	if err != nil {
		return err
	}
	if err := s.fetchOrigin(ctx, runner, r.Dir); err != nil {
		return err
	}
	target, err := s.upstream(ctx, r.Dir, branch)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(target, remotesPrefix+remoteName+"/") {
		target = remotesPrefix + remoteName + "/" + branch
	}
	exists, err := s.refExists(ctx, r.Dir, target)
	if err != nil || !exists {
		return err
	}
	ref := headsPrefix + branch
	ahead, behind, err := s.aheadBehind(ctx, r.Dir, ref, target)
	if err != nil {
		return err
	}
	switch {
	case behind == 0:
		return nil
	case ahead > 0:
		return &DivergedError{Ahead: ahead, Behind: behind}
	}

	if local[i].Current {
		if err := s.requireClean(ctx, r.Dir); err != nil {
			return err
		}
		return s.mergeForward(ctx, r.Dir, target)
	}
	// Moving a ref under another worktree would leave that worktree's files behind it.
	if local[i].inWorktree {
		return errBranchInUse
	}
	old, err := s.git.RevParse(ctx, r.Dir, "--verify", ref)
	if err != nil {
		return err
	}
	next, err := s.git.RevParse(ctx, r.Dir, "--verify", target)
	if err != nil {
		return err
	}
	// The old value makes git refuse when the branch has moved meanwhile.
	res, err := s.git.Run(ctx, git.Cmd{Dir: r.Dir, Sub: "update-ref", Args: []string{ref, next, old}})
	if err != nil {
		return s.remoteFailure(res, err)
	}
	return nil
}

// fetchOrigin fetches from origin with runner. It never touches tags.
func (s *Service) fetchOrigin(ctx context.Context, runner *git.Runner, dir string) error {
	res, err := runner.Run(ctx, git.Cmd{Dir: dir, Sub: "fetch",
		Args: []string{"--prune", "--no-tags", "--no-prune-tags", "--no-recurse-submodules", remoteName}})
	if err != nil {
		return s.remoteFailure(res, err)
	}
	return nil
}

func (s *Service) hasRemote(ctx context.Context, dir string) (bool, error) {
	res, err := s.git.Run(ctx, git.Cmd{Dir: dir, Sub: "remote", ReadOnly: true})
	if err != nil {
		return false, err
	}
	return slices.Contains(strings.Fields(string(res.Stdout)), remoteName), nil
}

// currentBranch is the branch HEAD points to, which may not have a commit yet.
func (s *Service) currentBranch(ctx context.Context, dir string) (string, error) {
	branch, err := s.git.SymbolicRef(ctx, dir)
	var gitErr *git.Error
	if errors.As(err, &gitErr) {
		return "", errRemoteDetached
	}
	return branch, err
}

// upstream is the full ref that branch follows, and "" when it follows none or has no commit
// yet.
func (s *Service) upstream(ctx context.Context, dir, branch string) (string, error) {
	res, err := s.git.Run(ctx, git.Cmd{Dir: dir, Sub: "rev-parse", ReadOnly: true,
		Args: []string{"--symbolic-full-name", branch + "@{upstream}"}})
	if err == nil {
		return strings.TrimSpace(string(res.Stdout)), nil
	}
	var gitErr *git.Error
	if !errors.As(err, &gitErr) {
		return "", err
	}
	// rev-parse also fails when the followed ref is gone; the configuration still names it.
	lines, err := s.refs(ctx, dir, headsPrefix+branch, "%(refname)%00%(upstream)")
	if err != nil {
		return "", err
	}
	for _, l := range lines {
		if name, up, ok := strings.Cut(l, "\x00"); ok && name == headsPrefix+branch {
			return up, nil
		}
	}
	return "", nil
}

func (s *Service) refExists(ctx context.Context, dir, ref string) (bool, error) {
	_, err := s.git.RevParse(ctx, dir, "--verify", "--quiet", ref)
	var gitErr *git.Error
	if errors.As(err, &gitErr) && gitErr.ExitCode == 1 {
		return false, nil
	}
	return err == nil, err
}

// aheadBehind counts the commits only on ours and only on theirs.
func (s *Service) aheadBehind(ctx context.Context, dir, ours, theirs string) (ahead, behind int, err error) {
	res, err := s.git.Run(ctx, git.Cmd{Dir: dir, Sub: "rev-list", ReadOnly: true,
		Args: []string{"--left-right", "--count", ours + "..." + theirs, "--"}})
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(string(res.Stdout))
	if len(f) == 2 {
		ahead, err = strconv.Atoi(f[0])
		if err == nil {
			behind, err = strconv.Atoi(f[1])
		}
		if err == nil {
			return ahead, behind, nil
		}
	}
	return 0, 0, errors.New("gitops: unexpected output of git rev-list")
}

func (s *Service) requireClean(ctx context.Context, dir string) error {
	clean, err := s.Clean(ctx, dir)
	if err != nil {
		return err
	}
	if !clean {
		return errCheckoutDirty
	}
	return nil
}

// remoteFailure is the sentence for a failed git command of a remote job.
func (s *Service) remoteFailure(res git.Result, err error) error {
	var gitErr *git.Error
	switch {
	case errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, git.ErrTimeout):
		return errRemoteTimeout
	case !errors.As(err, &gitErr):
		s.log.Error("running git for a remote job", "err", git.StripCredentials(err.Error()))
		return errRemoteRun
	}
	stderr := strings.ToLower(string(res.Stderr))
	switch {
	case lockHeld(res) || strings.Contains(stderr, "cannot lock ref"):
		return errChangeLocked
	case strings.Contains(stderr, "returned error: 403") || strings.Contains(stderr, "write access to repository not granted") ||
		strings.Contains(stderr, "remote: permission to "):
		return errRemoteForbidden
	}
	switch gitErr.Cause {
	case git.CauseAuthentication:
		return errRemoteSignIn
	case git.CauseNotFound:
		return errRemoteNotFound
	case git.CauseNetwork:
		return errRemoteNetwork
	case git.CauseDiskFull:
		return errRemoteDisk
	}
	return changeError("failed_precondition", git.StripCredentials(gitErr.Error()))
}

// pushFailure reads the porcelain answer of a refused push: the remote's own message when it
// said no, and otherwise what kept git from asking it.
func (s *Service) pushFailure(res git.Result, err error) error {
	var summary string
	for _, l := range strings.Split(string(res.Stdout), "\n") {
		if f := strings.Split(l, "\t"); len(f) == 3 && f[0] == "!" {
			summary = strings.TrimSpace(f[2])
			break
		}
	}
	if summary == "" {
		return s.remoteFailure(res, err)
	}
	if strings.HasPrefix(summary, "[rejected]") &&
		(strings.Contains(summary, "non-fast-forward") || strings.Contains(summary, "fetch first")) {
		return errPushBehind
	}
	message := "The remote rejected the push: " + git.StripCredentials(summary)
	if said := remoteMessage(string(res.Stderr)); said != "" {
		message += "\n" + said
	}
	return changeError("failed_precondition", message)
}

// remoteMessage is what the remote said: the "remote:" lines, without credentials and cut to
// their last maxRemoteMessage characters.
func remoteMessage(stderr string) string {
	var lines []string
	for _, l := range strings.FieldsFunc(stderr, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if said, ok := strings.CutPrefix(l, "remote:"); ok {
			if said = strings.TrimSpace(said); said != "" {
				lines = append(lines, said)
			}
		}
	}
	out := []rune(git.StripCredentials(strings.ToValidUTF8(strings.Join(lines, "\n"), "\uFFFD")))
	if len(out) > maxRemoteMessage {
		out = out[len(out)-maxRemoteMessage:]
	}
	return string(out)
}
