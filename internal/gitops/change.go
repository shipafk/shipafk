package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	maxChangePaths = 1000
	commitTimeout  = 5 * time.Minute

	// maxPathArgs bounds the bytes of the paths of one git command, so that the command line
	// fits on every system.
	maxPathArgs = 24000

	// maxStatusBytes bounds the status output that stage and discard read.
	maxStatusBytes = 32 << 20

	// maxCommitOutput bounds what is kept of the output of the hooks.
	maxCommitOutput = 4 << 20

	// maxHookTail is how many characters of that output an error carries.
	maxHookTail = 4096
)

func changeError(code, message string) *rpc.Error {
	return &rpc.Error{Code: serverError, DataCode: code, Message: message}
}

var (
	errChangeParams    = changeError("invalid_argument", "The parameters are not valid for this method.")
	errChangeCount     = changeError("invalid_argument", "Choose between 1 and 1,000 paths.")
	errChangeMessage   = changeError("invalid_argument", "Write a commit message.")
	errChangeDenied    = changeError("permission_denied", "This path is not inside the checkout.")
	errChangeNoPath    = changeError("not_found", "One of these paths has nothing git knows of.")
	errChangeLocked    = changeError("conflict", "Another git command holds a lock on this repository. Try again when it has finished.")
	errChangeIgnored   = changeError("failed_precondition", "One of these files is ignored by git.")
	errChangeTooMany   = changeError("failed_precondition", "There are too many changed files at once, so choose fewer paths.")
	errStagedOnly      = changeError("failed_precondition", "A path with only staged changes was left alone, and nothing was discarded; unstage it first.")
	errDiscardUnmerged = changeError("failed_precondition", "A file with a merge conflict cannot be discarded.")
	errDiscardIntent   = changeError("failed_precondition", "A file that is only marked to be added cannot be discarded; unstage it first.")
	errDiscardBlocked  = changeError("failed_precondition", "Something else now stands where a file would be restored, so move it away first.")
	errNothingStaged   = changeError("failed_precondition", "Nothing is staged to commit.")
	errDetached        = changeError("failed_precondition", "The head is detached, so create a branch before you commit.")
	errMerging         = changeError("failed_precondition", "A merge is not finished, so finish or abort it first.")
	errRebasing        = changeError("failed_precondition", "A rebase is not finished, so finish or abort it first.")
)

type changeParams struct {
	ProjectID string   `json:"project_id"`
	Root      string   `json:"root"`
	Paths     []string `json:"paths"`
	Message   string   `json:"message"`
}

// changeBegin resolves the checkout of a request and, for the main checkout, takes the
// project's lock. The returned function gives it back.
func (s *Service) changeBegin(ctx context.Context, p changeParams) (Root, func(), error) {
	r, err := s.Resolve(ctx, p.ProjectID, p.Root)
	if err != nil {
		return Root{}, nil, err
	}
	if !r.Main {
		return r, func() {}, nil
	}
	return r, s.Lock(r.ProjectID), nil
}

// stage serves git.stage.
func (s *Service) stage(ctx context.Context, req *rpc.Request) (any, error) {
	var p changeParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errChangeParams
	}
	r, unlock, err := s.changeBegin(ctx, p)
	if err != nil {
		return nil, err
	}
	defer unlock()
	paths, err := changePaths(r.Dir, p.Paths)
	if err != nil {
		return nil, err
	}
	entries, err := s.changedEntries(ctx, r.Dir, paths)
	if err != nil {
		return nil, err
	}
	// git add refuses a deletion that is staged already: there is nothing left to do for it.
	paths = slices.DeleteFunc(paths, func(want string) bool {
		found := false
		for _, e := range entries {
			if !e.under(want) {
				continue
			}
			if e.untracked || e.index != 'D' || e.worktree != '.' {
				return false
			}
			found = true
		}
		return found
	})
	if err := s.changeRun(ctx, r.Dir, "add", []string{"-A"}, paths); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// unstage serves git.unstage.
func (s *Service) unstage(ctx context.Context, req *rpc.Request) (any, error) {
	var p changeParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errChangeParams
	}
	r, unlock, err := s.changeBegin(ctx, p)
	if err != nil {
		return nil, err
	}
	defer unlock()
	paths, err := changePaths(r.Dir, p.Paths)
	if err != nil {
		return nil, err
	}
	head, err := s.headCommit(ctx, r.Dir)
	if err != nil {
		return nil, err
	}
	sub, flags := "restore", []string{"--staged"}
	if head == "" {
		// Before the first commit there is nothing to restore from. --cached leaves the
		// files on disk as they are.
		sub, flags = "rm", []string{"--cached", "-r", "-f", "-q"}
	}
	if err := s.changeRun(ctx, r.Dir, sub, flags, paths); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// discard serves git.discard. It checks every path before it changes anything.
func (s *Service) discard(ctx context.Context, req *rpc.Request) (any, error) {
	var p changeParams
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errChangeParams
	}
	r, unlock, err := s.changeBegin(ctx, p)
	if err != nil {
		return nil, err
	}
	defer unlock()
	paths, err := changePaths(r.Dir, p.Paths)
	if err != nil {
		return nil, err
	}
	entries, err := s.changedEntries(ctx, r.Dir, paths)
	if err != nil {
		return nil, err
	}
	root, err := confine.OpenRoot(r.Dir)
	if err != nil {
		return nil, errNotFound
	}
	defer root.Close()
	restore, trash, err := planDiscard(root, paths, entries)
	if err != nil {
		return nil, err
	}
	if len(trash) > 0 && s.cfg.Trash == nil {
		return nil, errUnavailable
	}
	// Restore first: it is the step a lock of git can refuse.
	if err := s.changeRun(ctx, r.Dir, "restore", []string{"--worktree"}, restore); err != nil {
		return nil, err
	}
	for _, name := range trash {
		if err := s.cfg.Trash(ctx, req, p.ProjectID, p.Root, name); err != nil {
			return nil, err
		}
	}
	return struct{}{}, nil
}

// planDiscard sorts the entries under the wanted paths into those git restores from the
// index and the untracked ones that go to the trash, or says why nothing may be done.
func planDiscard(root *confine.Root, paths []string, entries []changedEntry) (restore, trash []string, err error) {
	seen := map[string]bool{}
	for _, want := range paths {
		found, stagedOnly := false, true
		for _, e := range entries {
			if !e.under(want) {
				continue
			}
			found = true
			switch {
			case e.unmerged:
				return nil, nil, errDiscardUnmerged
			case e.untracked:
				stagedOnly = false
				if !seen[e.path] {
					name, err := checkChangePath(root, e.path)
					if err != nil {
						return nil, nil, err
					}
					trash = append(trash, name)
				}
			case e.index == '.' && e.worktree == 'A':
				// Restoring would empty the file: the index holds no content for it.
				return nil, nil, errDiscardIntent
			case e.worktree != '.':
				stagedOnly = false
				if !seen[e.path] {
					if blocked(root, e) {
						return nil, nil, errDiscardBlocked
					}
					restore = append(restore, e.path)
				}
			default:
				continue // staged only: left as it is
			}
			seen[e.path] = true
		}
		if found && stagedOnly {
			return nil, nil, errStagedOnly
		}
		if !found {
			if _, err := root.Lstat(want); err != nil {
				return nil, nil, errChangeNoPath
			}
		}
	}
	return restore, trash, nil
}

// blocked reports whether restoring e would overwrite something git status did not list
// under it: a parent that is no longer a folder, or anything at the place of a deleted file.
func blocked(root *confine.Root, e changedEntry) bool {
	parts := strings.Split(e.path, "/")
	for i := 1; i < len(parts); i++ {
		fi, err := root.Lstat(strings.Join(parts[:i], "/"))
		if errors.Is(err, fs.ErrNotExist) {
			return false
		}
		if err != nil || !fi.IsDir() {
			return true
		}
	}
	if e.worktree != 'D' {
		return false
	}
	_, err := root.Lstat(e.path)
	return !errors.Is(err, fs.ErrNotExist)
}

// commit serves git.commit.
func (s *Service) commit(ctx context.Context, req *rpc.Request) (any, error) {
	var p changeParams
	caller, ok := req.Principal.(rpc.Caller)
	if !ok || json.Unmarshal(req.Params, &p) != nil {
		return nil, errChangeParams
	}
	if strings.TrimSpace(p.Message) == "" || strings.ContainsRune(p.Message, 0) {
		return nil, errChangeMessage
	}
	r, unlock, err := s.changeBegin(ctx, p)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.commitAllowed(ctx, r.Dir); err != nil {
		return nil, err
	}
	name, email, err := s.Identity(ctx, caller.MemberID())
	if err != nil {
		return nil, err
	}

	// The one command that runs the repository's hooks.
	opts := s.cfg.Git
	opts.Config = slices.DeleteFunc(slices.Clone(opts.Config), func(c git.ConfigPair) bool {
		return strings.EqualFold(c.Key, "core.hooksPath")
	})
	opts.Timeout = commitTimeout
	opts.MaxStdout, opts.MaxStderr = maxCommitOutput, maxCommitOutput
	runner, err := git.New(opts)
	if err != nil {
		return nil, err
	}
	before, err := s.headCommit(ctx, r.Dir)
	if err != nil {
		return nil, err
	}
	res, runErr := runner.Run(ctx, git.Cmd{
		Dir: r.Dir, Sub: "commit", Args: []string{"-q", "--no-gpg-sign", "-F", "-"},
		Author: &git.Signature{Name: name, Email: email},
		Stdin:  []byte(p.Message),
	})
	after, err := s.headCommit(ctx, r.Dir)
	if runErr != nil && (err != nil || after == "" || after == before) {
		return nil, commitError(res, runErr)
	}
	// A commit that exists is a success, even when a later hook kept git from ending well.
	sha, err := s.git.RevParse(ctx, r.Dir, "--short", "HEAD")
	if err != nil {
		return nil, err
	}
	return map[string]string{"sha": sha}, nil
}

// commitAllowed refuses the states in which no commit is made.
func (s *Service) commitAllowed(ctx context.Context, dir string) error {
	out, err := s.git.RevParse(ctx, dir, "--git-path", "MERGE_HEAD", "--git-path", "rebase-merge", "--git-path", "rebase-apply")
	if err != nil {
		return err
	}
	for i, name := range strings.Split(out, "\n") {
		name = filepath.FromSlash(strings.TrimSpace(name))
		if !filepath.IsAbs(name) {
			name = filepath.Join(dir, name)
		}
		if _, err := os.Stat(name); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if i == 0 {
			return errMerging
		}
		return errRebasing
	}
	// Conflicts without a merge head, as a stash leaves them.
	res, err := s.git.Run(ctx, git.Cmd{Dir: dir, Sub: "ls-files", Args: []string{"-u", "-z"}, ReadOnly: true})
	if err != nil {
		return err
	}
	if len(res.Stdout) > 0 {
		return errMerging
	}
	var gitErr *git.Error
	if _, err := s.git.SymbolicRef(ctx, dir); errors.As(err, &gitErr) {
		return errDetached
	} else if err != nil {
		return err
	}
	_, err = s.git.Run(ctx, git.Cmd{Dir: dir, Sub: "diff", Args: []string{"--cached", "--quiet", "--no-ext-diff"}, ReadOnly: true})
	switch {
	case err == nil:
		return errNothingStaged
	case errors.As(err, &gitErr) && gitErr.ExitCode == 1:
		return nil
	}
	return err
}

// commitError is the answer of a commit that made no commit.
func commitError(res git.Result, err error) error {
	if lockHeld(res) {
		return errChangeLocked
	}
	var message string
	var gitErr *git.Error
	switch {
	case errors.Is(err, git.ErrTimeout):
		message = "The commit took longer than 5 minutes and was stopped."
	case errors.As(err, &gitErr):
		message = "The commit failed, and a hook of this repository may have refused it."
	default:
		return err
	}
	out := []rune(strings.TrimSpace(strings.ToValidUTF8(git.StripCredentials(string(res.Stdout))+string(res.Stderr), "\uFFFD")))
	if len(out) > maxHookTail {
		out = out[len(out)-maxHookTail:]
	}
	if len(out) > 0 {
		message += "\n" + string(out)
	}
	return changeError("failed_precondition", message)
}

// lockHeld reports whether git stopped at one of its own lock files. The file is never
// removed here: another git may still be writing.
func lockHeld(res git.Result) bool {
	return strings.Contains(string(res.Stderr), ".lock': File exists")
}

// headCommit returns the commit of HEAD, and "" before the first commit.
func (s *Service) headCommit(ctx context.Context, dir string) (string, error) {
	sha, err := s.git.RevParse(ctx, dir, "-q", "--verify", "HEAD")
	var gitErr *git.Error
	if errors.As(err, &gitErr) && gitErr.ExitCode == 1 {
		return "", nil
	}
	return sha, err
}

// changePaths checks the paths of a request through confine and returns them cleaned, each
// once.
func changePaths(dir string, paths []string) ([]string, error) {
	if len(paths) == 0 || len(paths) > maxChangePaths {
		return nil, errChangeCount
	}
	root, err := confine.OpenRoot(dir)
	if err != nil {
		return nil, errNotFound
	}
	defer root.Close()
	out := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, p := range paths {
		name, err := checkChangePath(root, p)
		if err != nil {
			return nil, err
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

// checkChangePath returns p cleaned when it stays inside the root. A path that does not
// exist is allowed, because a deletion is a change too: each existing part of it is checked.
func checkChangePath(root *confine.Root, p string) (string, error) {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\:") ||
		slices.Contains(strings.Split(p, "/"), "..") {
		return "", errChangeDenied
	}
	p = path.Clean(p)
	parts := strings.Split(p, "/")
	for i := range parts {
		fi, err := root.Lstat(strings.Join(parts[:i+1], "/"))
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return "", errChangeDenied
		}
		if fi.Mode().IsRegular() {
			break // nothing lies below a file
		}
	}
	return p, nil
}

// pathBatches turns paths into literal pathspecs, so that no character of a name is a
// pattern, in groups that each fit one command line.
func pathBatches(paths []string) [][]string {
	var out [][]string
	var batch []string
	size := 0
	for _, p := range paths {
		spec := ":(literal)" + p
		if len(batch) > 0 && size+len(spec) > maxPathArgs {
			out, batch, size = append(out, batch), nil, 0
		}
		batch = append(batch, spec)
		size += len(spec) + 1
	}
	if len(batch) > 0 {
		out = append(out, batch)
	}
	return out
}

// changeRun runs git sub flags -- paths, and nothing when there are no paths.
func (s *Service) changeRun(ctx context.Context, dir, sub string, flags, paths []string) error {
	for _, batch := range pathBatches(paths) {
		args := append(append(slices.Clone(flags), "--"), batch...)
		res, err := s.git.Run(ctx, git.Cmd{Dir: dir, Sub: sub, Args: args})
		if err == nil {
			continue
		}
		var gitErr *git.Error
		if !errors.As(err, &gitErr) {
			return err
		}
		switch stderr := string(res.Stderr); {
		case lockHeld(res):
			return errChangeLocked
		case strings.Contains(stderr, "did not match"):
			return errChangeNoPath
		case strings.Contains(stderr, "ignored by one of your .gitignore"):
			return errChangeIgnored
		}
		return err
	}
	return nil
}

// changedEntry is one record of git status --porcelain=v2.
type changedEntry struct {
	path                string
	index, worktree     byte // '.' is unchanged; unset for an untracked entry
	untracked, unmerged bool
}

// under reports whether the entry is the wanted path or lies inside it.
func (e changedEntry) under(want string) bool {
	p := strings.TrimSuffix(e.path, "/") // an untracked repository ends in a slash
	return want == "." || p == want || strings.HasPrefix(p, want+"/")
}

// changedEntries lists what git status reports under paths, every untracked file included
// and a rename as its two sides.
func (s *Service) changedEntries(ctx context.Context, dir string, paths []string) ([]changedEntry, error) {
	opts := s.cfg.Git
	opts.MaxStdout = maxStatusBytes
	runner, err := git.New(opts)
	if err != nil {
		return nil, err
	}
	var out []changedEntry
	for _, batch := range pathBatches(paths) {
		args := append([]string{"--porcelain=v2", "-z", "--untracked-files=all", "--no-renames", "--"}, batch...)
		res, err := runner.Run(ctx, git.Cmd{Dir: dir, Sub: "status", Args: args, ReadOnly: true})
		if err != nil {
			return nil, err
		}
		if res.StdoutTruncated {
			return nil, errChangeTooMany
		}
		for _, rec := range strings.Split(string(res.Stdout), "\x00") {
			if name, ok := strings.CutPrefix(rec, "? "); ok {
				out = append(out, changedEntry{path: name, untracked: true})
				continue
			}
			// "1 XY ..." has eight fields before the path, "u XY ..." has ten.
			fields := 9
			if strings.HasPrefix(rec, "u ") {
				fields = 11
			} else if !strings.HasPrefix(rec, "1 ") {
				continue
			}
			f := strings.SplitN(rec, " ", fields)
			if len(f) != fields || len(f[1]) != 2 {
				return nil, errors.New("gitops: unexpected output of git status")
			}
			out = append(out, changedEntry{path: f[fields-1], index: f[1][0], worktree: f[1][1], unmerged: fields == 11})
		}
	}
	return out, nil
}
