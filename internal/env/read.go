package env

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	// maxFiles bounds the env files of one project.
	maxFiles = 100
	// maxFileBytes is the largest env file that is read.
	maxFileBytes = 1 << 20
	// secretRunes is the length of the shortest value the masker gets.
	secretRunes = 8
	// secretsKept is how long the values of a project are used before the files are read again.
	secretsKept = 10 * time.Second
	// maskDots stands for the hidden part of a value.
	maskDots = "••••"
)

var (
	errNoProject  = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This project does not exist."}
	errNoFile     = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This env file does not exist."}
	errNoKey      = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This key is not in the file."}
	errUnreadable = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "This file cannot be read as an env file."}

	errTooLarge = errors.New("env: the file is too large")
)

// File is one env file of a project's main checkout.
type File struct {
	Path        string   // relative to the main checkout
	Environment string   // the environment of the project file that uses it, or empty
	Protected   bool     // the environment is protected
	MinRole     rpc.Role // of the environment; zero when it sets none
	Tracked     bool     // git tracks the file
	Keys        int      // how many keys it holds
}

// MaskedEntry is one key of an env file with its value masked.
type MaskedEntry struct {
	Key, Masked, Comment string
	Flagged              bool
}

// Caller is who asks for a value or changes one, taken from the connection and never from
// the params.
type Caller struct {
	MemberID, DeviceID string
	Role               rpc.Role
}

// valueRole is the lowest role that may see or change the values of f. The environment's
// min_role can raise it but never lower it.
func valueRole(f File) rpc.Role {
	need := max(f.MinRole, rpc.RoleMember)
	if f.Protected {
		need = max(need, rpc.RoleAdmin)
	}
	return need
}

// checkValueRole refuses a role that may not see or change the values of f.
func checkValueRole(f File, role rpc.Role) error {
	need := valueRole(f)
	if role >= need {
		return nil
	}
	return &rpc.Error{Code: -32000, DataCode: "permission_denied", RequiredRole: need.String(),
		Message: "Your role cannot see or change the values of this file."}
}

// found is one env file as the walk saw it.
type found struct {
	path   string
	repo   string // the folder of the git checkout that holds it, "" for the main checkout
	inRepo bool
	info   fs.FileInfo
}

// checkout is the opened main checkout of a project with its env files.
type checkout struct {
	dir      string
	root     *confine.Root
	settings project.Settings
	files    []found // sorted by path
}

// scan opens the main checkout and finds its env files. The caller closes the root.
func (s *Service) scan(ctx context.Context, projectID string) (*checkout, error) {
	dir, err := s.cfg.Project(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoProject
	}
	if err != nil {
		return nil, fmt.Errorf("env: the project folder: %w", err)
	}
	root, err := confine.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("env: the main checkout: %w", err)
	}
	c := &checkout{dir: dir, root: root, settings: project.LoadSettings(dir, s.log)}
	if c.files, err = walk(ctx, root, c.settings.EnvGlobs); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("env: looking for env files: %w", err)
	}
	return c, nil
}

// walk returns the first maxFiles regular files that match globs, the least deep first. It
// follows no link and enters no node_modules, .git or worktree.
func walk(ctx context.Context, root *confine.Root, globs []string) ([]found, error) {
	type folder struct {
		path, repo string
		inRepo     bool
	}
	var out []found
	queue := []folder{{}}
	for len(queue) > 0 && len(out) < maxFiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir := queue[0]
		queue = queue[1:]
		entries, err := readDir(root, dir.path)
		if err != nil {
			if dir.path == "" {
				return nil, err
			}
			continue
		}
		if i := slices.IndexFunc(entries, func(e fs.DirEntry) bool { return e.Name() == ".git" }); i >= 0 {
			if dir.path != "" && entries[i].Type().IsRegular() && linkedWorktree(root, path.Join(dir.path, ".git")) {
				continue
			}
			dir.repo, dir.inRepo = dir.path, true
		}
		for _, e := range entries {
			name := path.Join(dir.path, e.Name())
			switch {
			case e.Type().IsDir():
				if !strings.EqualFold(e.Name(), "node_modules") && !strings.EqualFold(e.Name(), ".git") {
					queue = append(queue, folder{path: name, repo: dir.repo, inRepo: dir.inRepo})
				}
			case e.Type().IsRegular() && len(out) < maxFiles && matches(globs, name):
				// A name the confined root refuses is left out.
				info, err := root.Lstat(name)
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
				out = append(out, found{path: name, repo: dir.repo, inRepo: dir.inRepo, info: info})
			}
		}
	}
	slices.SortFunc(out, func(a, b found) int { return strings.Compare(a.path, b.path) })
	return out, nil
}

// readDir returns the entries of a folder of the checkout, sorted by name.
func readDir(root *confine.Root, name string) ([]fs.DirEntry, error) {
	f, err := root.OpenDir(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

// linkedWorktree reports whether the .git file name belongs to a git worktree. A submodule
// has such a file too and is part of the checkout.
func linkedWorktree(root *confine.Root, name string) bool {
	data, err := readFile(root, name)
	if err != nil {
		return false
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return false
	}
	gitDir = filepath.ToSlash(strings.TrimSpace(gitDir))
	return path.Base(path.Dir(gitDir)) == "worktrees"
}

// matches reports whether a glob names the file: a glob with a slash is matched against the
// whole path, any other against the name in every folder.
func matches(globs []string, name string) bool {
	return slices.ContainsFunc(globs, func(g string) bool {
		subject := name
		if !strings.Contains(g, "/") {
			subject = path.Base(name)
		}
		ok, err := path.Match(g, subject)
		return err == nil && ok
	})
}

// readFile reads a regular file of the checkout. A link is refused, also one that took the
// place of the file just now.
func readFile(root *confine.Root, name string) ([]byte, error) {
	named, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !named.Mode().IsRegular() {
		return nil, confine.ErrDenied
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(named, opened) {
		return nil, confine.ErrDenied
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, errTooLarge
	}
	return data, nil
}

// entriesOf reads and parses one env file.
func entriesOf(root *confine.Root, name string) ([]Entry, error) {
	data, err := readFile(root, name)
	if err != nil {
		return nil, err
	}
	doc, err := Parse(data)
	if err != nil {
		return nil, err
	}
	return doc.Entries(), nil
}

// describe fills in what the environments of the project file say about each file. Of
// several environments that name one file the strictest counts.
func (c *checkout) describe() []File {
	out := make([]File, len(c.files))
	for i, f := range c.files {
		out[i].Path = f.path
	}
	names := make([]string, 0, len(c.settings.Environments))
	for name := range c.settings.Environments {
		names = append(names, name)
	}
	slices.Sort(names)
	strictest := make([]rpc.Role, len(out))
	for _, name := range names {
		environment := c.settings.Environments[name]
		if environment.EnvFile == "" {
			continue
		}
		clean := path.Clean(environment.EnvFile)
		// The same file under another spelling, such as a link or other letter case.
		same, err := c.root.Stat(clean)
		if err != nil {
			same = nil
		}
		need := valueRole(File{Protected: environment.Protected, MinRole: environment.MinRole})
		for i, f := range c.files {
			if f.path != clean && (same == nil || !os.SameFile(same, f.info)) {
				continue
			}
			out[i].Protected = out[i].Protected || environment.Protected
			out[i].MinRole = max(out[i].MinRole, environment.MinRole)
			if need > strictest[i] {
				strictest[i], out[i].Environment = need, name
			}
		}
	}
	return out
}

// tracked marks the files git tracks, asking each checkout about its own files.
func (s *Service) tracked(ctx context.Context, c *checkout, files []File) error {
	repos := map[string][]int{}
	for i, f := range c.files {
		if f.inRepo {
			repos[f.repo] = append(repos[f.repo], i)
		}
	}
	if len(repos) == 0 {
		return nil
	}
	// No member: listing the index needs no sign-in.
	runner, err := s.cfg.Git.Runner(ctx, "")
	if err != nil {
		return fmt.Errorf("env: git: %w", err)
	}
	for repo, indexes := range repos {
		args := []string{"-z", "--"}
		byName := map[string]int{}
		for _, i := range indexes {
			name := c.files[i].path
			if repo != "" {
				name = strings.TrimPrefix(name, repo+"/")
			}
			byName[name] = i
			args = append(args, ":(literal)"+name)
		}
		res, err := runner.Run(ctx, git.Cmd{Dir: filepath.Join(c.dir, filepath.FromSlash(repo)),
			Sub: "ls-files", Args: args, ReadOnly: true})
		if err != nil {
			return fmt.Errorf("env: which files git tracks: %w", err)
		}
		for name := range strings.SplitSeq(string(res.Stdout), "\x00") {
			if i, ok := byName[name]; ok {
				files[i].Tracked = true
			}
		}
	}
	return nil
}

// Mapping returns the env files of the project and what the project file says about each.
func (s *Service) Mapping(ctx context.Context, projectID string) ([]File, error) {
	c, err := s.scan(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer c.root.Close()
	files := c.describe()
	for i := range files {
		// A file that cannot be read is listed with no keys.
		entries, err := entriesOf(c.root, files[i].Path)
		if err != nil {
			continue
		}
		keys := map[string]bool{}
		for _, e := range entries {
			if e.Key != "" {
				keys[e.Key] = true
			}
		}
		files[i].Keys = len(keys)
	}
	if err := s.tracked(ctx, c, files); err != nil {
		return nil, err
	}
	return files, nil
}

// Secrets returns the values the masker hides for the project. It returns nil when it cannot
// tell, which is different from an empty slice: the masker then keeps what it had, and drops
// what it cannot mask.
func (s *Service) Secrets(ctx context.Context, projectID string) []string {
	if v, ok := s.cache.Load(projectID); ok {
		if held := v.(*heldValues); s.cfg.Clock.Now().Sub(held.read) < secretsKept && held.unchanged() {
			return slices.Clone(held.values)
		}
	}
	read := s.cfg.Clock.Now()
	c, err := s.scan(ctx, projectID)
	if err != nil {
		return nil
	}
	defer c.root.Close()
	held := &heldValues{read: read, dir: c.dir, times: map[string]time.Time{}, values: []string{}}
	for _, f := range c.files {
		if ctx.Err() != nil {
			return nil
		}
		held.times[f.path] = f.info.ModTime()
		entries, err := entriesOf(c.root, f.path)
		if err != nil {
			// A file that is gone, refused, too large or not an env file has no values to give.
			// Any other failure means the values are not known.
			var pathErr *fs.PathError
			if errors.As(err, &pathErr) && !errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			continue
		}
		for _, e := range entries {
			if utf8.RuneCountInString(e.Value) >= secretRunes {
				held.values = append(held.values, e.Value)
			}
		}
	}
	slices.Sort(held.values)
	held.values = slices.Compact(held.values)
	s.cache.Store(projectID, held)
	return slices.Clone(held.values)
}

// heldValues is what Secrets read last for one project. It is not changed once stored.
type heldValues struct {
	read   time.Time
	dir    string
	times  map[string]time.Time // by path, of every env file
	values []string
}

// unchanged reports whether every file still has the time it had when it was read.
func (h *heldValues) unchanged() bool {
	root, err := confine.OpenRoot(h.dir)
	if err != nil {
		return false
	}
	defer root.Close()
	for name, was := range h.times {
		info, err := root.Lstat(name)
		if err != nil || !info.ModTime().Equal(was) {
			return false
		}
	}
	return true
}

// lookup returns the file of the mapping that has exactly this path.
func (s *Service) lookup(ctx context.Context, projectID, name string) (File, error) {
	files, err := s.Mapping(ctx, projectID)
	if err != nil {
		return File{}, err
	}
	i := slices.IndexFunc(files, func(f File) bool { return f.Path == name })
	if i < 0 {
		return File{}, errNoFile
	}
	return files[i], nil
}

// load reads the entries of a file of the mapping.
func (s *Service) load(ctx context.Context, projectID, name string) ([]Entry, error) {
	dir, err := s.cfg.Project(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("env: the project folder: %w", err)
	}
	root, err := confine.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("env: the main checkout: %w", err)
	}
	defer root.Close()
	entries, err := entriesOf(root, name)
	if err != nil {
		return nil, errUnreadable
	}
	return entries, nil
}

// Get returns the entries of one file with the values masked.
func (s *Service) Get(ctx context.Context, projectID, path string) ([]MaskedEntry, error) {
	file, err := s.lookup(ctx, projectID, path)
	if err != nil {
		return nil, err
	}
	entries, err := s.load(ctx, projectID, file.Path)
	if err != nil {
		return nil, err
	}
	out := make([]MaskedEntry, len(entries))
	for i, e := range entries {
		out[i] = MaskedEntry{Key: e.Key, Masked: maskValue(e.Value), Comment: e.Comment, Flagged: e.Flagged}
	}
	return out, nil
}

// Reveal returns one value to by, after the audit entry is written.
func (s *Service) Reveal(ctx context.Context, by Caller, projectID, path, key string) (string, error) {
	file, err := s.lookup(ctx, projectID, path)
	if err != nil {
		return "", err
	}
	if err := checkValueRole(file, by.Role); err != nil {
		return "", err
	}
	entries, err := s.load(ctx, projectID, file.Path)
	if err != nil {
		return "", err
	}
	// Of a key that is set twice the last one counts.
	at := -1
	for i, e := range entries {
		if key != "" && e.Key == key {
			at = i
		}
	}
	if at < 0 {
		return "", errNoKey
	}
	err = s.cfg.Audit.Record(ctx, audit.Entry{
		MemberID: by.MemberID, DeviceID: by.DeviceID, Action: "env.reveal",
		Target: file.Path + "#" + key,
		Detail: map[string]string{"project_id": projectID, "file": file.Path, "key": key},
	})
	if err != nil {
		return "", fmt.Errorf("env: the reveal is refused, it cannot be recorded: %w", err)
	}
	return entries[at].Value, nil
}

var urlScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]{0,31}://`)

// maskValue hides a value. Under 12 characters nothing of it shows. Of a longer one at most a
// third shows: its two ends, or of a URL the scheme and the part after the last slash or @.
func maskValue(value string) string {
	n := utf8.RuneCountInString(value)
	if n < 12 {
		return maskDots
	}
	if scheme := urlScheme.FindString(value); scheme != "" {
		rest := value[len(scheme):]
		// A query or fragment often carries a password or token.
		if i := strings.IndexAny(rest, "?#"); i >= 0 {
			rest = rest[:i]
		}
		tail := ""
		if i := strings.LastIndexAny(rest, "/@"); i >= 0 {
			tail = rest[i+1:]
		}
		if utf8.RuneCountInString(tail) > n/3 {
			tail = ""
		}
		return scheme + maskDots + tail
	}
	runes := []rune(value)
	shown := min(8, n/3)
	head := (shown + 1) / 2
	return string(runes[:head]) + maskDots + string(runes[n-(shown-head):])
}
