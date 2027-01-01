package project

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/shipafk/shipafk/internal/brand"
	ofs "github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
)

var (
	errAdopted = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This folder is already a project."}
	errNoRoot  = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "No workspace folder is configured on this server."}
	// errNoClone answers the clone sources until S58 implements them.
	errNoClone = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "Cloning a repository is not available on this server yet."}
)

const (
	maxSlug     = 40
	maxSuffix   = 10000
	emptyBranch = "main"
	// firstMessage is the message of the first commit of an empty project.
	firstMessage = "Initial commit"
	fallback     = "project" // the slug base of a name with no ASCII letter or digit
)

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// reserved holds the Windows device names, which no folder may be called.
var reserved = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true}

func init() {
	for i := range 10 {
		reserved["com"+strconv.Itoa(i)] = true
		reserved["lpt"+strconv.Itoa(i)] = true
	}
}

type createParams struct {
	Source string `json:"source"`
	Path   string `json:"path"`
	Name   string `json:"name"`
}

type created struct {
	Project project `json:"project"`
	JobID   *string `json:"job_id"` // null: nothing is cloned
}

func (s *Service) createProject(ctx context.Context, req *rpc.Request) (any, error) {
	return s.createIn(ctx, req, "")
}

// createIn is createProject with the daemon's data directory, which adopt refuses (D-59);
// "" when it is not known.
func (s *Service) createIn(ctx context.Context, req *rpc.Request, dataDir string) (any, error) {
	var p createParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, invalid("The parameters are not valid for this method.")
	}
	s.create.Lock()
	defer s.create.Unlock()
	if err := s.room(ctx); err != nil {
		return nil, err
	}
	var id string
	var err error
	switch p.Source {
	case "adopt":
		id, err = s.adopt(ctx, p.Path, dataDir)
	case "empty":
		caller, ok := req.Principal.(rpc.Caller)
		if !ok {
			return nil, errDenied
		}
		id, err = s.empty(ctx, caller.MemberID(), p.Name)
	default: // github and url: the clone job of S58
		return nil, errNoClone
	}
	if err != nil {
		return nil, err
	}
	pr, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	s.log.Info("project created", "project_id", id, "source", p.Source)
	return created{Project: pr}, nil
}

// adopt records an existing repository where it is. The path is canonicalised before any
// check, so a symlink or dot-dot cannot get around the hosted home rule, and git only reads
// (rev-parse, symbolic-ref and config with --no-optional-locks): nothing in the tree is written. The
// data directory, a folder inside it and a folder containing it are refused (D-59), compared
// on canonical paths by file identity.
func (s *Service) adopt(ctx context.Context, path, dataDir string) (string, error) {
	if path == "" || strings.ContainsRune(path, 0) || !filepath.IsAbs(path) {
		return "", invalid("The path must be the absolute path of a folder on the server.")
	}
	dir, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", invalid("The folder does not exist on the server.")
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", invalid("The path is not a folder.")
	}
	if dataDir != "" {
		data, err := filepath.EvalSymlinks(dataDir)
		if err != nil {
			data = filepath.Clean(dataDir)
		}
		if ofs.Within(dir, data) || ofs.Within(data, dir) {
			return "", invalid("The server's data folder, a folder inside it or a folder that contains it cannot be adopted.")
		}
	}
	if s.cfg.Hosted && !s.underHome(dir) {
		return "", invalid("On a hosted server only folders inside your home folder can be adopted.")
	}
	top, err := s.cfg.Git.RevParse(ctx, dir, "--show-toplevel")
	if ge := (*git.Error)(nil); errors.As(err, &ge) {
		return "", invalid("The folder is not a git repository with a working tree.")
	} else if err != nil {
		return "", err
	}
	if t, err := filepath.EvalSymlinks(filepath.FromSlash(top)); err != nil || t != dir {
		return "", invalid("The folder is inside a git repository but is not its top folder.")
	}
	var one int
	switch err := s.cfg.DB.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE path = ?`, dir).Scan(&one); {
	case err == nil:
		return "", errAdopted
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	branch, _ := s.cfg.Git.SymbolicRef(ctx, dir) // a detached HEAD names no branch
	slug, _, err := s.claim(ctx, s.cfg.WorkspaceRoot, filepath.Base(dir), false)
	if err != nil {
		return "", err
	}
	return s.insert(ctx, slug, filepath.Base(dir), dir, branch, s.origin(ctx, dir), true)
}

// underHome reports whether the canonical dir is the home folder or inside it.
func (s *Service) underHome(dir string) bool {
	if !filepath.IsAbs(s.cfg.Home) {
		return false
	}
	home, err := filepath.EvalSymlinks(s.cfg.Home)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(home, dir)
	return err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// empty creates <root>/<slug>, runs git init -b main in it and makes a first commit without
// files, because a session on a branch of its own starts from a commit. Only a repository
// that is made here gets one: an adopted or cloned one is left as it is.
func (s *Service) empty(ctx context.Context, memberID, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", invalid("The project needs a name.")
	}
	if strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) }) {
		return "", invalid("The project name contains control characters.")
	}
	if !filepath.IsAbs(s.cfg.WorkspaceRoot) {
		return "", errNoRoot
	}
	if err := os.MkdirAll(s.cfg.WorkspaceRoot, 0o755); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(s.cfg.WorkspaceRoot)
	if err != nil {
		return "", err
	}
	slug, dir, err := s.claim(ctx, root, name, true)
	if err != nil {
		return "", err
	}
	id, err := "", s.cfg.Git.Init(ctx, dir, emptyBranch)
	if err == nil {
		err = s.firstCommit(ctx, dir, memberID)
	}
	if err == nil {
		id, err = s.insert(ctx, slug, name, dir, emptyBranch, "", false)
	}
	if err != nil {
		_ = os.RemoveAll(dir) // the folder claim just created
		return "", err
	}
	return id, nil
}

// firstCommit makes the commit without files of a new empty project, in the member's name.
func (s *Service) firstCommit(ctx context.Context, dir, memberID string) error {
	author := git.Signature{Name: brand.Name, Email: brand.Slug + "@localhost"}
	if s.cfg.Identity != nil {
		if name, email, err := s.cfg.Identity(ctx, memberID); err == nil {
			author = git.Signature{Name: name, Email: email}
		} else {
			s.log.Warn("the first commit of a project carries the server's name", "error_type", fmt.Sprintf("%T", err))
		}
	}
	_, err := s.cfg.Git.Run(ctx, git.Cmd{Dir: dir, Sub: "commit",
		Args:   []string{"-q", "--allow-empty", "--no-gpg-sign", "--no-verify", "-m", firstMessage},
		Author: &author,
	})
	return err
}

// claim returns the first free slug for name: no projects row has it (archived rows count)
// and no entry of that name exists in root. With mkdir it also creates <root>/<slug>; Mkdir
// fails on any existing entry, so the folder is new. A slug is [a-z0-9-] only, so the
// folder is always a direct child of root.
func (s *Service) claim(ctx context.Context, root, name string, mkdir bool) (string, string, error) {
	base := slugBase(name)
	for n := 1; n <= maxSuffix; n++ {
		slug := suffixed(base, n)
		if reserved[slug] || !slugRe.MatchString(slug) {
			continue
		}
		var one int
		switch err := s.cfg.DB.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE slug = ?`, slug).Scan(&one); {
		case err == nil:
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return "", "", err
		}
		if root == "" {
			return slug, "", nil
		}
		dir := filepath.Join(root, slug)
		if mkdir {
			err := os.Mkdir(dir, 0o755)
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return slug, dir, err
		}
		if _, err := os.Lstat(dir); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", "", err
		}
		return slug, dir, nil
	}
	return "", "", errors.New("project: no free slug")
}

// slugBase derives a slug from user text: ASCII letters lowercased and digits kept, every
// other run of characters one hyphen, no hyphen at either end, at most maxSlug characters.
func slugBase(name string) string {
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
	if len(slug) > maxSlug {
		slug = strings.TrimRight(slug[:maxSlug], "-")
	}
	if slug == "" {
		return fallback
	}
	return slug
}

// suffixed is base for n 1, else base-n with base cut so the result fits maxSlug.
func suffixed(base string, n int) string {
	if n == 1 {
		return base
	}
	suf := "-" + strconv.Itoa(n)
	if len(base)+len(suf) > maxSlug {
		base = strings.TrimRight(base[:maxSlug-len(suf)], "-")
	}
	return base + suf
}

// insert adds the project's row. remote is kept here because the repository's own
// configuration can be changed by anything that works in the folder.
func (s *Service) insert(ctx context.Context, slug, name, dir, branch, remote string, adopted bool) (string, error) {
	a := 0
	if adopted {
		a = 1
	}
	id := s.cfg.IDs.ULID()
	_, err := s.cfg.DB.ExecContext(ctx,
		`INSERT INTO projects(id, slug, name, path, adopted, default_branch, remote_url, created_at)
			VALUES (?,?,?,?,?,?,NULLIF(?,''),?)`,
		id, slug, name, dir, a, branch, remote, s.cfg.Clock.Now().UnixMilli())
	return id, err
}
