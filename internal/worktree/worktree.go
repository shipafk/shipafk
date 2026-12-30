// Package worktree gives a session its own folder and branch (F-17), prepares it and
// watches for files that two sessions both change. Only internal/git starts git.
package worktree

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/status/doctor"
)

const serverError = -32000

var (
	errNoCommits = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "This project has no commits yet. Make a first commit, then start a session."}
	errNoDefault = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "This project's default branch was not found. Choose a base branch, then start a session."}
	errNoBase = &rpc.Error{Code: serverError, DataCode: "invalid_argument",
		Message: "The base branch was not found in this project."}
	errUnchecked = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "This project's default branch was not found, so unlanded commits cannot be checked."}
	errDiskLow = &rpc.Error{Code: serverError, DataCode: "resource_exhausted",
		Message: "This server has less than 1 GiB of free disk space, so it cannot create a worktree."}
	errNoName = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "No free branch or folder name was found. Try another session name."}
	errNotTree = &rpc.Error{Code: serverError, DataCode: "permission_denied",
		Message: "This is not a session worktree of this project."}
	errSubmodules = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "This worktree contains submodules, so it is only removed with confirmation."}
)

const (
	worktreesDir = "worktrees" // below the data folder, one folder per project
	minFreeDisk  = 1 << 30
	maxTreeSlug  = 40
	noNameSlug   = "session" // the slug of a name with no ASCII letter or digit
	nameAttempts = 5
	maxUnlanded  = 50
	maxSubject   = 100 // characters of one commit line in a refusal
)

var (
	projectIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// deviceRe matches the Windows device names, which no folder may be called.
	deviceRe = regexp.MustCompile(`^(?:con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
)

// Project is what a worktree needs to know of its project.
type Project struct {
	ID            string
	Dir           string // the main checkout
	DefaultBranch string
	Settings      project.Settings // setup, shell and worktree_include
}

// Tree is the worktree of one session, in the folder worktrees/<project_id>/<slug>.
type Tree struct {
	Dir, Branch, BaseBranch, BaseCommit string
}

// Config configures the service. Git and DataDir are required.
type Config struct {
	DB      *sql.DB     // the projects
	Git     *git.Runner // with hooks off
	Clock   clock.Clock // nil: the real clock
	Logger  *slog.Logger
	DataDir string // the worktrees are below it
	// BeforeRemove, when set, is called by Remove with the tree's folder once the removal is
	// allowed and directly before the folder is removed. An error stops the removal.
	BeforeRemove func(ctx context.Context, projectID, dir string) error
}

// Service creates, prepares and removes worktrees.
type Service struct {
	cfg Config
	log *slog.Logger

	locks  sync.Map                          // project id to *sync.Mutex: one change of a repository's worktrees at a time
	free   func(path string) (uint64, error) // free bytes of the file system holding path
	suffix func() (string, error)            // four hex digits
}

// New returns the service. It does not start git.
func New(cfg Config) (*Service, error) {
	if cfg.Git == nil || cfg.DataDir == "" {
		return nil, errors.New("worktree: Git and DataDir are required")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{cfg: cfg, log: cfg.Logger, free: freeDisk, suffix: randomSuffix}, nil
}

// freeDisk is the space this user can still write on the volume holding path.
func freeDisk(path string) (uint64, error) {
	env, err := doctor.SystemEnv()
	if err != nil {
		return 0, err
	}
	free, _, err := env.Disk(path)
	return free, err
}

func randomSuffix() (string, error) {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Create adds a worktree with a new branch for a session, starting at base; "" is the
// default branch. A base that does not resolve is refused before anything is made.
func (s *Service) Create(ctx context.Context, p Project, sessionID, name, base string) (Tree, error) {
	if !projectIDRe.MatchString(p.ID) {
		return Tree{}, errors.New("worktree: the project id is not valid")
	}
	free, err := s.free(s.cfg.DataDir)
	if err != nil {
		return Tree{}, fmt.Errorf("worktree: read the free disk space: %w", err)
	}
	if free < minFreeDisk {
		return Tree{}, errDiskLow
	}
	commit, baseBranch, err := s.resolveBase(ctx, p, base)
	if err != nil {
		return Tree{}, err
	}
	defer s.lock(p.ID)()

	root := filepath.Join(s.cfg.DataDir, worktreesDir, p.ID)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return Tree{}, err
	}
	// git records real paths, so the tree is named by its real path too.
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return Tree{}, err
	}
	slug := treeSlug(name)
	for attempt := range nameAttempts {
		suffix, err := s.suffix()
		if err != nil {
			return Tree{}, err
		}
		branch := brand.BranchPrefix + slug + "-" + suffix
		if _, taken, err := s.commitOf(ctx, p.Dir, "refs/heads/"+branch); err != nil {
			return Tree{}, err
		} else if taken {
			continue
		}
		// The folder is the slug alone when that is free. After any clash it carries the
		// suffix, which also gets past a stale registration of a folder that is gone.
		dir := filepath.Join(root, slug)
		if attempt > 0 || entryExists(dir) {
			dir = filepath.Join(root, slug+"-"+suffix)
		}
		if entryExists(dir) {
			continue
		}
		res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: p.Dir, Sub: "worktree", Args: []string{"add", "-b", branch, dir, commit}})
		if err == nil {
			s.log.Info("worktree created", "project_id", p.ID, "session_id", sessionID)
			return Tree{Dir: dir, Branch: branch, BaseBranch: baseBranch, BaseCommit: commit}, nil
		}
		msg := string(res.Stderr)
		if strings.Contains(msg, "a branch named") { // not ours, so it stays
			continue
		}
		if strings.Contains(msg, "already exists") || strings.Contains(msg, "already registered") {
			// git makes the branch before it looks at the folder.
			s.dropBranch(ctx, p.Dir, branch, commit)
			continue
		}
		s.discard(ctx, p.Dir, dir, branch, commit)
		return Tree{}, err
	}
	return Tree{}, errNoName
}

// resolveBase returns the commit a new tree starts at and the name it was found by. It
// only reads, and never falls back to another branch.
func (s *Service) resolveBase(ctx context.Context, p Project, base string) (commit, name string, err error) {
	name, rev := base, base
	if base == "" {
		name, rev = p.DefaultBranch, ""
		if name != "" {
			rev = "refs/heads/" + name
		}
	}
	if rev != "" && !strings.ContainsFunc(rev, unicode.IsControl) {
		commit, ok, err := s.commitOf(ctx, p.Dir, rev)
		if err != nil {
			return "", "", err
		}
		if ok {
			return commit, name, nil
		}
	}
	res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: p.Dir, Sub: "rev-list", Args: []string{"--max-count=1", "--all"}, ReadOnly: true})
	switch {
	case err != nil:
		return "", "", err
	case strings.TrimSpace(string(res.Stdout)) == "":
		return "", "", errNoCommits
	case base == "":
		return "", "", errNoDefault
	}
	return "", "", errNoBase
}

// commitOf is the commit rev names in the repository of dir. ok is false when git says
// there is none; every other failure is an error.
func (s *Service) commitOf(ctx context.Context, dir, rev string) (commit string, ok bool, err error) {
	out, err := s.cfg.Git.RevParse(ctx, dir, "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if ge := (*git.Error)(nil); errors.As(err, &ge) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	// Some versions of git print --end-of-options before the answer.
	f := strings.Fields(out)
	if len(f) == 0 {
		return "", false, nil
	}
	return f[len(f)-1], true, nil
}

// discard removes what a failed or cancelled "worktree add" left behind. The caller holds
// the project's lock and saw that neither the folder nor the branch existed.
func (s *Service) discard(ctx context.Context, repo, dir, branch, commit string) {
	ctx = context.WithoutCancel(ctx)
	if entryExists(dir) {
		_, _ = s.cfg.Git.Run(ctx, git.Cmd{Dir: repo, Sub: "worktree", Args: []string{"remove", "--force", dir}})
	}
	s.dropBranch(ctx, repo, branch, commit)
}

// dropBranch deletes a branch that "worktree add" made, only if it still points at the
// commit it was made from.
func (s *Service) dropBranch(ctx context.Context, repo, branch, commit string) {
	_, _ = s.cfg.Git.Run(context.WithoutCancel(ctx), git.Cmd{Dir: repo, Sub: "update-ref", Args: []string{"-d", "refs/heads/" + branch, commit}})
}

// Changed returns the files changed since the merge base, uncommitted ones included.
func (s *Service) Changed(ctx context.Context, t Tree) ([]string, error) {
	base, err := s.Base(ctx, t)
	if err != nil {
		return nil, err
	}
	res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: t.Dir, Sub: "diff", ReadOnly: true,
		Args: []string{"--name-only", "-z", "--no-renames", "--no-ext-diff", "--ignore-submodules=none", base, "HEAD", "--"}})
	if err != nil {
		return nil, err
	}
	files := s.records(res)
	uncommitted, err := s.uncommitted(ctx, t.Dir)
	if err != nil {
		return nil, err
	}
	files = append(files, uncommitted...)
	slices.Sort(files)
	return slices.Compact(files), nil
}

// Base returns the commit where the work of a tree began: the merge base of its branch and
// its base branch, or the commit it was made from when they have none.
func (s *Service) Base(ctx context.Context, t Tree) (string, error) {
	base := t.BaseCommit
	if name := strings.TrimPrefix(t.BaseBranch, "refs/heads/"); name != "" {
		for _, ref := range []string{"refs/heads/" + name, "refs/remotes/" + name} {
			commit, ok, err := s.commitOf(ctx, t.Dir, ref)
			if err != nil {
				return "", err
			}
			if ok {
				base = commit
				break
			}
		}
	}
	res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: t.Dir, Sub: "merge-base", Args: []string{"HEAD", base}, ReadOnly: true})
	if ge := (*git.Error)(nil); errors.As(err, &ge) {
		base = t.BaseCommit // no common history with the base branch any more
	} else if err != nil {
		return "", err
	} else {
		base = strings.TrimSpace(string(res.Stdout))
	}
	return base, nil
}

// uncommitted returns the files of dir that differ from HEAD, untracked ones included. The
// flags override a repository setting that would hide some of them.
func (s *Service) uncommitted(ctx context.Context, dir string) ([]string, error) {
	res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "status", ReadOnly: true,
		Args: []string{"--porcelain=v1", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=none"}})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range s.records(res) {
		if len(r) > 3 { // "XY path"
			out = append(out, r[3:])
		}
	}
	return out, nil
}

// records splits NUL-terminated output. A record that the output limit cut is dropped.
func (s *Service) records(res git.Result) []string {
	parts := strings.Split(string(res.Stdout), "\x00")
	parts = parts[:len(parts)-1] // what follows the last NUL is empty or cut
	if res.StdoutTruncated {
		s.log.Warn("the list of changed files is too long and was cut", "files", len(parts))
	}
	return parts
}

// Unlanded returns the subjects of the commits that are not on the default branch.
func (s *Service) Unlanded(ctx context.Context, p Project, t Tree) ([]string, error) {
	if p.DefaultBranch == "" {
		return nil, errUnchecked
	}
	def, ok, err := s.commitOf(ctx, p.Dir, "refs/heads/"+p.DefaultBranch)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errUnchecked
	}
	tip, ok, err := s.commitOf(ctx, p.Dir, "refs/heads/"+t.Branch)
	if err != nil || !ok { // a branch that is gone has no commits
		return nil, err
	}
	return s.subjects(ctx, p.Dir, def+".."+tip)
}

// subjects lists at most maxUnlanded commits of a revision range as "<short sha> <subject>".
func (s *Service) subjects(ctx context.Context, dir string, revs ...string) ([]string, error) {
	// --no-show-signature: a repository's own settings must not start a signature program.
	args := []string{fmt.Sprintf("--max-count=%d", maxUnlanded), "--format=%h %s", "--no-show-signature", "--no-decorate"}
	res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "log", Args: append(append(args, revs...), "--"), ReadOnly: true})
	if err != nil {
		return nil, err
	}
	var out []string
	for l := range strings.SplitSeq(string(res.Stdout), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

// Remove removes a worktree. Without force, work that has not landed refuses it.
func (s *Service) Remove(ctx context.Context, p Project, t Tree, force bool) error {
	dir, err := s.treeDir(p.ID, t.Dir)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(t.Branch, brand.BranchPrefix) {
		return errNotTree
	}
	defer s.lock(p.ID)()

	missing := !entryExists(dir)
	if !force {
		if err := s.checkLanded(ctx, p, t, dir, missing); err != nil {
			return err
		}
	}
	if s.cfg.BeforeRemove != nil {
		if err := s.cfg.BeforeRemove(ctx, p.ID, t.Dir); err != nil {
			return err
		}
	}
	if err := s.removeDir(ctx, p, dir, missing, force); err != nil {
		return err
	}
	ref := "refs/heads/" + t.Branch
	if _, ok, err := s.commitOf(ctx, p.Dir, ref); err != nil || !ok {
		return err
	}
	if !force {
		// Look again: a commit may have been made since the first check.
		left, err := s.Unlanded(ctx, p, t)
		if err != nil {
			return err
		}
		if len(left) > 0 {
			return refusal(0, left)
		}
	}
	if _, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: p.Dir, Sub: "branch", Args: []string{"-D", t.Branch}}); err != nil {
		// git keeps a branch that another checkout uses. Without force it has landed, so
		// keeping it loses nothing.
		if force {
			return err
		}
		s.log.Warn("the worktree is removed but its branch was kept", "project_id", p.ID, "error", err)
	}
	return nil
}

// checkLanded refuses a removal that would lose work: commits that are not on the default
// branch, uncommitted files, or commits that only a detached HEAD of the tree holds.
func (s *Service) checkLanded(ctx context.Context, p Project, t Tree, dir string, missing bool) error {
	commits, err := s.Unlanded(ctx, p, t)
	if err != nil {
		return err
	}
	files := 0
	if !missing {
		changed, err := s.uncommitted(ctx, dir)
		if err != nil {
			return err
		}
		files = len(changed)
		_, err = s.cfg.Git.SymbolicRef(ctx, dir)
		if ge := (*git.Error)(nil); errors.As(err, &ge) { // detached
			lost, err := s.subjects(ctx, dir, "HEAD", "--not", "--branches", "--tags", "--remotes")
			if err != nil {
				return err
			}
			commits = append(commits, lost...)
		} else if err != nil {
			return err
		}
	}
	if files == 0 && len(commits) == 0 {
		return nil
	}
	return refusal(files, commits)
}

// refusal is the failed_precondition that says what a removal would lose.
func refusal(files int, commits []string) error {
	var b strings.Builder
	b.WriteString("The worktree was not removed because it has work that has not landed.")
	if files > 0 {
		fmt.Fprintf(&b, " Uncommitted files: %d.", files)
	}
	if len(commits) > 0 {
		b.WriteString(" Unlanded commits:")
		for _, c := range commits[:min(len(commits), maxUnlanded)] {
			if r := []rune(c); len(r) > maxSubject {
				c = string(r[:maxSubject])
			}
			b.WriteString("\n" + c)
		}
	}
	return &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: b.String()}
}

// removeDir removes the folder of a tree and git's record of it. dir comes from treeDir.
func (s *Service) removeDir(ctx context.Context, p Project, dir string, missing, force bool) error {
	prune := git.Cmd{Dir: p.Dir, Sub: "worktree", Args: []string{"prune"}}
	if missing {
		_, err := s.cfg.Git.Run(ctx, prune)
		return err
	}
	args := []string{"remove"}
	if force {
		args = append(args, "--force", "--force") // twice also removes a locked tree
	}
	res, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: p.Dir, Sub: "worktree", Args: append(args, dir)})
	ge := (*git.Error)(nil)
	switch {
	case err == nil || !errors.As(err, &ge):
		return err
	case !force && strings.Contains(string(res.Stderr), "submodules"):
		return errSubmodules
	case !force:
		return err
	}
	// git refuses a tree that is broken, for example without its .git file.
	root, err := confine.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(filepath.Base(dir)); err != nil {
		return err
	}
	_, err = s.cfg.Git.Run(ctx, prune)
	return err
}

// treeDir returns the real path of dir if it is a folder directly below
// worktrees/<projectID>/, present or not, and refuses every other path.
func (s *Service) treeDir(projectID, dir string) (string, error) {
	if !projectIDRe.MatchString(projectID) || !filepath.IsAbs(dir) {
		return "", errNotTree
	}
	dir = filepath.Clean(dir)
	root, err := filepath.EvalSymlinks(filepath.Join(s.cfg.DataDir, worktreesDir, projectID))
	if err != nil {
		return "", errNotTree
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return "", errNotTree
	}
	ri, err1 := os.Stat(root)
	pi, err2 := os.Stat(parent)
	if err1 != nil || err2 != nil || !os.SameFile(ri, pi) {
		return "", errNotTree
	}
	full := filepath.Join(root, filepath.Base(dir))
	switch fi, err := os.Lstat(full); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", err
	case !fi.IsDir(): // a link or a file
		return "", errNotTree
	}
	return full, nil
}

// Sweep drops git's records of worktrees whose folders are gone, in every project. One
// project that fails does not stop the others.
func (s *Service) Sweep(ctx context.Context) error {
	if s.cfg.DB == nil {
		return errors.New("worktree: Sweep needs DB")
	}
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id, path FROM projects`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var projects []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Dir); err != nil {
			return err
		}
		projects = append(projects, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var errs []error
	for _, p := range projects {
		if fi, err := os.Stat(p.Dir); err != nil || !fi.IsDir() {
			continue // the checkout is gone, so there is nothing to repair
		}
		unlock := s.lock(p.ID)
		_, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: p.Dir, Sub: "worktree", Args: []string{"prune"}})
		unlock()
		if err != nil {
			s.log.Warn("worktrees not pruned", "project_id", p.ID, "error", err)
			errs = append(errs, fmt.Errorf("project %s: %w", p.ID, err))
		}
		if ctx.Err() != nil {
			break
		}
	}
	return errors.Join(errs...)
}

// lock takes the project's lock and returns the function that releases it.
func (s *Service) lock(projectID string) func() {
	v, _ := s.locks.LoadOrStore(projectID, new(sync.Mutex))
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// entryExists reports whether something, a link included, is at path. An entry that cannot
// be looked at counts as there.
func entryExists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// treeSlug makes a folder and branch part from a session name: ASCII letters in lower case
// and digits, every other run of characters one dash, at most maxTreeSlug characters.
func treeSlug(name string) string {
	var b strings.Builder
	gap := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if gap && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			gap = false
		} else {
			gap = true
		}
	}
	slug := b.String()
	if len(slug) > maxTreeSlug {
		slug = strings.TrimRight(slug[:maxTreeSlug], "-")
	}
	switch {
	case slug == "":
		return noNameSlug
	case deviceRe.MatchString(slug):
		return noNameSlug + "-" + slug
	}
	return slug
}
