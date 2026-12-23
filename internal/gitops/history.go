package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
)

// maxLog is the largest number of commits one git.log answers.
const maxLog = 200

// logFormat is one commit: SHA, author time in seconds, author name and subject, separated by
// the unit separator. The subject comes last, so it may hold that byte itself.
const logFormat = "--format=%H%x1f%at%x1f%an%x1f%s"

var errLogParams = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Ask for 1 to 200 commits."}

type logCommit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
	Author  string `json:"author"`
	TS      int64  `json:"ts"` // milliseconds
}

type logResult struct {
	Commits []logCommit `json:"commits"`
}

// history serves git.log.
func (s *Service) history(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
		Root      string `json:"root"`
		Limit     int    `json:"limit"`
	}
	if json.Unmarshal(req.Params, &p) != nil || p.Limit < 1 || p.Limit > maxLog {
		return nil, errLogParams
	}
	root, err := s.Resolve(ctx, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}

	// Exit status 1 is a repository without commits; git log would fail on it.
	_, err = s.git.RevParse(ctx, root.Dir, "--verify", "--quiet", "HEAD")
	var gitErr *git.Error
	if errors.As(err, &gitErr) && gitErr.ExitCode == 1 {
		return logResult{Commits: []logCommit{}}, nil
	}
	if err != nil {
		return nil, err
	}

	res, err := s.git.Run(ctx, git.Cmd{Dir: root.Dir, Sub: "log", ReadOnly: true, Args: []string{
		"-z", "--no-show-signature", "--encoding=UTF-8", logFormat,
		"--max-count=" + strconv.Itoa(p.Limit), "HEAD", "--",
	}})
	if err != nil {
		return nil, err
	}
	return logResult{Commits: parseLog(string(res.Stdout), res.StdoutTruncated)}, nil
}

// parseLog reads the NUL-terminated records of logFormat. When the output was cut, the last
// record has no terminator and is left out.
func parseLog(out string, truncated bool) []logCommit {
	records := strings.Split(out, "\x00")
	if truncated {
		records = records[:len(records)-1]
	}
	commits := []logCommit{}
	for _, record := range records {
		f := strings.SplitN(record, "\x1f", 4)
		if len(f) != 4 {
			continue
		}
		seconds, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			seconds = 0 // a commit with a date git cannot read
		}
		commits = append(commits, logCommit{SHA: f[0], TS: seconds * 1000, Author: f[2], Subject: f[3]})
	}
	return commits
}

const (
	headsPrefix   = "refs/heads/"
	remotesPrefix = "refs/remotes/"
)

var (
	errBranchParams   = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Name a project and a branch."}
	errBranchName     = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This is not a valid branch name."}
	errBranchReserved = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Branch names that start with " + brand.BranchPrefix + " are kept for sessions."}
	errBranchExists   = &rpc.Error{Code: serverError, DataCode: "conflict", Message: "A branch with this name, or one that clashes with it, already exists."}
	errBranchRemotes  = &rpc.Error{Code: serverError, DataCode: "conflict", Message: "Several remotes have this branch. Name it with its remote."}
	errBranchInUse    = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "A session's worktree is using this branch."}
	errBranchNoCommit = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "Make a first commit before creating a branch."}
	errCheckoutDirty  = &rpc.Error{Code: serverError, DataCode: "main_checkout_dirty", Message: "The main checkout has uncommitted changes."}
)

type branchInfo struct {
	Name     string  `json:"name"`
	Current  bool    `json:"current"`
	Upstream *string `json:"upstream"`
}

type branchesResult struct {
	Branches []branchInfo `json:"branches"`
}

// localBranch is one head with what only checkout needs to know about it.
type localBranch struct {
	branchInfo
	inWorktree bool // checked out in a worktree, the main checkout included
}

// branches serves git.branches.
func (s *Service) branches(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
	}
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errBranchParams
	}
	root, err := s.Resolve(ctx, p.ProjectID, rootMain)
	if err != nil {
		return nil, err
	}
	return s.branchList(ctx, root.Dir)
}

// branchCreate serves git.branch.create.
func (s *Service) branchCreate(ctx context.Context, req *rpc.Request) (any, error) {
	projectID, name, err := branchParams(req)
	if err != nil {
		return nil, err
	}
	root, err := s.Resolve(ctx, projectID, rootMain)
	if err != nil {
		return nil, err
	}
	defer s.Lock(projectID)()

	if err := s.checkBranchName(ctx, root.Dir, name); err != nil {
		return nil, err
	}
	if strings.HasPrefix(name, brand.BranchPrefix) {
		return nil, errBranchReserved
	}
	local, err := s.localBranches(ctx, root.Dir)
	if err != nil {
		return nil, err
	}
	if clashes(local, name) {
		return nil, errBranchExists
	}
	_, err = s.git.RevParse(ctx, root.Dir, "--verify", "--quiet", "HEAD")
	var gitErr *git.Error
	if errors.As(err, &gitErr) && gitErr.ExitCode == 1 {
		return nil, errBranchNoCommit
	}
	if err != nil {
		return nil, err
	}
	res, err := s.git.Run(ctx, git.Cmd{Dir: root.Dir, Sub: "branch", Args: []string{"--no-track", name, "HEAD"}})
	if err != nil {
		return nil, branchError(res, err)
	}
	return s.branchList(ctx, root.Dir)
}

// checkout serves git.checkout. The name from the request only selects a ref: git gets the
// names of refs that exist.
func (s *Service) checkout(ctx context.Context, req *rpc.Request) (any, error) {
	projectID, name, err := branchParams(req)
	if err != nil {
		return nil, err
	}
	root, err := s.Resolve(ctx, projectID, rootMain)
	if err != nil {
		return nil, err
	}
	defer s.Lock(projectID)()

	clean, err := s.Clean(ctx, root.Dir)
	if err != nil {
		return nil, err
	}
	if !clean {
		return nil, errCheckoutDirty
	}
	local, err := s.localBranches(ctx, root.Dir)
	if err != nil {
		return nil, err
	}

	var args []string
	if i := slices.IndexFunc(local, func(b localBranch) bool { return b.Name == name }); i >= 0 {
		// The current branch is in the main checkout itself; any other one is elsewhere.
		if local[i].inWorktree && !local[i].Current {
			return nil, errBranchInUse
		}
		// No branch made by git starts with a dash, and git would read one as an option.
		if strings.HasPrefix(name, "-") {
			return nil, errBranchName
		}
		args = []string{"--no-guess", name}
	} else {
		ref, short, err := s.remoteBranch(ctx, root.Dir, name, local)
		if err != nil {
			return nil, err
		}
		args = []string{"--no-guess", "--create", short, "--track", ref}
	}
	res, err := s.git.Run(ctx, git.Cmd{Dir: root.Dir, Sub: "switch", Args: args})
	if err != nil {
		return nil, branchError(res, err)
	}
	return s.branchList(ctx, root.Dir)
}

// remoteBranch finds the remote head that name means, written with its remote or without,
// and returns its ref and the name of the local branch that will track it.
func (s *Service) remoteBranch(ctx context.Context, dir, name string, local []localBranch) (ref, short string, err error) {
	res, err := s.git.Run(ctx, git.Cmd{Dir: dir, Sub: "remote", ReadOnly: true})
	if err != nil {
		return "", "", err
	}
	remotes := strings.Fields(string(res.Stdout))
	lines, err := s.refs(ctx, dir, remotesPrefix, "%(refname)")
	if err != nil {
		return "", "", err
	}
	heads := map[string]bool{}
	for _, l := range lines {
		if !strings.HasSuffix(l, "/HEAD") {
			heads[l] = true
		}
	}

	// Written with its remote.
	for _, remote := range remotes {
		branch, ok := strings.CutPrefix(name, remote+"/")
		if !ok || !heads[remotesPrefix+name] {
			continue
		}
		if strings.HasPrefix(branch, brand.BranchPrefix) {
			return "", "", errBranchReserved
		}
		if slices.ContainsFunc(local, func(b localBranch) bool { return b.Name == branch }) {
			return "", "", &rpc.Error{Code: serverError, DataCode: "conflict",
				Message: "A local branch " + branch + " already exists. Check out " + branch + " instead."}
		}
		if clashes(local, branch) {
			return "", "", errBranchExists
		}
		return remotesPrefix + name, branch, nil
	}

	// Written without one.
	var found []string
	for _, remote := range remotes {
		if r := remotesPrefix + remote + "/" + name; heads[r] {
			found = append(found, r)
		}
	}
	switch {
	case len(found) == 0:
		return "", "", errNotFound
	case strings.HasPrefix(name, brand.BranchPrefix):
		return "", "", errBranchReserved
	case len(found) > 1:
		return "", "", errBranchRemotes
	case clashes(local, name):
		return "", "", errBranchExists
	}
	return found[0], name, nil
}

// branchParams reads the params of the two methods that take a branch name.
func branchParams(req *rpc.Request) (projectID, name string, err error) {
	var p struct {
		ProjectID string `json:"project_id"`
		Name      string `json:"name"`
	}
	if json.Unmarshal(req.Params, &p) != nil {
		return "", "", errBranchParams
	}
	return p.ProjectID, p.Name, nil
}

// checkBranchName asks git whether name can be a branch. git expands forms like @{-1}, so
// only a name that comes back unchanged is taken.
func (s *Service) checkBranchName(ctx context.Context, dir, name string) error {
	if strings.ContainsRune(name, 0) {
		return errBranchName
	}
	res, err := s.git.Run(ctx, git.Cmd{Dir: dir, Sub: "check-ref-format", Args: []string{"--branch", name}, ReadOnly: true})
	var gitErr *git.Error
	if errors.As(err, &gitErr) {
		return errBranchName
	}
	if err != nil {
		return err
	}
	if strings.TrimSuffix(string(res.Stdout), "\n") != name {
		return errBranchName
	}
	return nil
}

// clashes reports whether git cannot hold name beside the local branches: the same name, or
// one that would need a ref to be a folder too.
func clashes(local []localBranch, name string) bool {
	return slices.ContainsFunc(local, func(b localBranch) bool {
		return b.Name == name || strings.HasPrefix(b.Name, name+"/") || strings.HasPrefix(name, b.Name+"/")
	})
}

// branchError turns git's refusal of a name that is taken into conflict. A file system that
// ignores letter case finds clashes that clashes does not.
func branchError(res git.Result, err error) error {
	if strings.Contains(string(res.Stderr), "already exists") {
		return errBranchExists
	}
	return err
}

// branchList is the answer of all three branch methods.
func (s *Service) branchList(ctx context.Context, dir string) (branchesResult, error) {
	local, err := s.localBranches(ctx, dir)
	if err != nil {
		return branchesResult{}, err
	}
	out := branchesResult{Branches: []branchInfo{}}
	for _, b := range local {
		out.Branches = append(out.Branches, b.branchInfo)
	}
	return out, nil
}

func (s *Service) localBranches(ctx context.Context, dir string) ([]localBranch, error) {
	lines, err := s.refs(ctx, dir, headsPrefix, "%(refname)%00%(upstream)%00%(HEAD)%00%(worktreepath)")
	if err != nil {
		return nil, err
	}
	var out []localBranch
	for _, l := range lines {
		// A worktree path may hold any byte, so it comes last and only its presence counts.
		f := strings.SplitN(l, "\x00", 4)
		if len(f) != 4 {
			continue
		}
		b := localBranch{
			branchInfo: branchInfo{Name: strings.TrimPrefix(f[0], headsPrefix), Current: f[2] == "*"},
			inWorktree: f[3] != "",
		}
		if f[1] != "" {
			// The upstream is a local branch when the remote is ".".
			up := strings.TrimPrefix(strings.TrimPrefix(f[1], remotesPrefix), headsPrefix)
			b.Upstream = &up
		}
		out = append(out, b)
	}
	return out, nil
}

// refs runs for-each-ref below prefix and returns its lines. A cut list is an error: a
// missing ref would change what a name means.
func (s *Service) refs(ctx context.Context, dir, prefix, format string) ([]string, error) {
	res, err := s.git.Run(ctx, git.Cmd{Dir: dir, Sub: "for-each-ref", ReadOnly: true,
		Args: []string{"--format=" + format, prefix}})
	if err != nil {
		return nil, err
	}
	if res.StdoutTruncated {
		return nil, errors.New("gitops: the list of refs is too long")
	}
	return strings.FieldsFunc(string(res.Stdout), func(r rune) bool { return r == '\n' }), nil
}
