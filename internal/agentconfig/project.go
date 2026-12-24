// The files of a project. They are read from the default branch, so that everyone sees the
// same, and a change lands like any other: one commit of the member on a short branch, made
// in a worktree of its own, then handed to landing. Nothing here writes to the main checkout
// or the default branch, and nothing here logs or returns a file's content.
package agentconfig

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

const (
	projectBranchPrefix = "config/"
	projectWorktrees    = "worktrees" // below the data folder, as the session worktrees are
	projectSessionName  = "Configuration"

	// projectMissingEtag is the etag of a file that the default branch does not have. No
	// blob id looks like it.
	projectMissingEtag = "missing"

	projectMaxFile  = 256 << 10
	projectMaxFiles = 200 // of one kind in a list
	projectAttempts = 5   // to find a free branch and folder name
)

var (
	errProjectUnknown = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This project does not exist."}
	errProjectNoBase  = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "This project's default branch has no commit yet."}
	errProjectNoLanding = &rpc.Error{Code: serverError, DataCode: "unavailable",
		Message: "Landing is not available on this server, so project configuration cannot be changed."}
	errProjectChanged = &rpc.Error{Code: serverError, DataCode: "conflict",
		Message: "This file has changed in the meantime."}
	errProjectNoFile = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This file does not exist."}
	errProjectKeep   = &rpc.Error{Code: serverError, DataCode: "invalid_argument",
		Message: "This file cannot be deleted, only emptied."}
	errProjectNotFile = &rpc.Error{Code: serverError, DataCode: "permission_denied",
		Message: "This path is not a regular file of the project."}
	errProjectTooLarge = &rpc.Error{Code: serverError, DataCode: "invalid_argument",
		Message: "A configuration file can be 256 KiB or less."}
	errProjectIgnored = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "This file is ignored by git, so it cannot be committed."}
)

// projectStore holds the files of a project, whose changes land like any other.
type projectStore struct {
	cfg   *Config
	locks sync.Map // project id to *sync.Mutex: one change or cleanup of a project at a time
}

func newProjectStore(cfg *Config) store {
	p := &projectStore{cfg: cfg}
	if cfg.Landings != nil {
		cfg.Landings.OnLanded(p.landed)
	}
	return p
}

// projectRepo is the default branch of one project, read with the caller's sign-in.
type projectRepo struct {
	id, dir string
	head    string // the commit of the default branch
	runner  *git.Runner
	layout  []agent.ConfigFile
}

// projectBlob is one entry of the default branch's tree.
type projectBlob struct {
	oid     string
	size    int
	regular bool
}

func (p *projectStore) lock(projectID string) (unlock func()) {
	v, _ := p.locks.LoadOrStore(projectID, new(sync.Mutex))
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// open reads what a call needs of its project.
func (p *projectStore) open(ctx context.Context, t Target) (projectRepo, error) {
	r := projectRepo{id: t.ProjectID}
	var branch string
	err := p.cfg.DB.QueryRowContext(ctx, `SELECT path, default_branch FROM projects WHERE id = ? AND archived_at IS NULL`,
		t.ProjectID).Scan(&r.dir, &branch)
	if errors.Is(err, sql.ErrNoRows) {
		return r, errProjectUnknown
	}
	if err != nil {
		return r, fmt.Errorf("agentconfig: read the project: %w", err)
	}
	if branch == "" {
		return r, errProjectNoBase
	}
	if r.runner, err = p.cfg.Git.Runner(ctx, t.MemberID); err != nil {
		return r, err
	}
	r.head, err = r.runner.RevParse(ctx, r.dir, "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if _, none := errors.AsType[*git.Error](err); none {
		return r, errProjectNoBase
	}
	if err != nil {
		return r, err
	}
	env, err := p.cfg.Env.MemberEnv(ctx, t.MemberID)
	if err != nil {
		return r, err
	}
	r.layout = t.Agent.ConfigFiles(agent.ScopeProject, r.dir, env)
	return r, nil
}

// tree returns the entries of the default branch at and below paths.
func (r projectRepo) tree(ctx context.Context, paths []string) (map[string]projectBlob, error) {
	out := map[string]projectBlob{}
	if len(paths) == 0 {
		return out, nil // without a path git would list the whole project
	}
	res, err := r.runner.Run(ctx, git.Cmd{Dir: r.dir, Sub: "ls-tree", ReadOnly: true,
		Args: append([]string{"-r", "-l", "-z", "--full-tree", r.head, "--"}, paths...)})
	if err != nil {
		return nil, err
	}
	if res.StdoutTruncated {
		return nil, errors.New("agentconfig: the list of configuration files is too long")
	}
	for _, record := range strings.Split(string(res.Stdout), "\x00") {
		meta, name, ok := strings.Cut(record, "\t")
		f := strings.Fields(meta) // mode, type, object, size
		if !ok || len(f) != 4 {
			continue
		}
		size, _ := strconv.Atoi(f[3]) // "-" for what is not a blob
		out[name] = projectBlob{oid: f[2], size: size, regular: f[1] == "blob" && (f[0] == "100644" || f[0] == "100755")}
	}
	return out, nil
}

func (r projectRepo) content(ctx context.Context, b projectBlob) (string, error) {
	if !b.regular {
		return "", errProjectNotFile
	}
	if b.size > projectMaxFile {
		return "", errProjectTooLarge
	}
	res, err := r.runner.Run(ctx, git.Cmd{Dir: r.dir, Sub: "show", Args: []string{"--no-textconv", b.oid}, ReadOnly: true})
	if err != nil {
		return "", err
	}
	return string(res.Stdout), nil
}

// projectPath reports whether name is a plain path inside a checkout, outside git's folder.
func projectPath(name string) bool {
	first, _, _ := strings.Cut(name, "/")
	return name != "." && path.Clean(name) == name && filepath.IsLocal(filepath.FromSlash(name)) &&
		!strings.ContainsAny(name, "\x00\\:") && !strings.EqualFold(first, ".git")
}

// projectCandidates lists the paths file may have, the adapter's preferred one first.
func projectCandidates(layout []agent.ConfigFile, file ID) []string {
	var out []string
	for _, f := range layout {
		if f.ReadOnly || Kind(f.Kind) != file.Kind || f.Pattern != (file.Name != "") {
			continue
		}
		name := f.Path
		if f.Pattern {
			if strings.Count(name, "*") != 1 {
				continue
			}
			name = strings.Replace(name, "*", file.Name, 1)
		}
		if projectPath(name) {
			out = append(out, name)
		}
	}
	return out
}

// locate returns where file is on the default branch. A nil blob means it is not there, and
// the path is where it is created.
func (r projectRepo) locate(ctx context.Context, file ID) (string, *projectBlob, error) {
	paths := projectCandidates(r.layout, file)
	if len(paths) == 0 {
		return "", nil, errInvalidID
	}
	tree, err := r.tree(ctx, paths)
	if err != nil {
		return "", nil, err
	}
	for _, name := range paths {
		if b, ok := tree[name]; ok {
			return name, &b, nil
		}
	}
	// Nothing is there. A link or a file in the place of one of its folders is refused,
	// and not reported as a file that can be made.
	var above []string
	for _, name := range paths {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			above = append(above, dir)
		}
	}
	// The tree holds files and links, never folders, so any entry of these names is one.
	entries, err := r.tree(ctx, above)
	if err != nil {
		return "", nil, err
	}
	for _, dir := range above {
		if _, ok := entries[dir]; ok {
			return "", nil, errProjectNotFile
		}
	}
	return paths[0], nil, nil
}

func (p *projectStore) list(ctx context.Context, t Target) ([]File, error) {
	p.tidy(ctx, t.ProjectID)
	r, err := p.open(ctx, t)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, f := range r.layout {
		name := f.Path
		if f.Pattern {
			// The folders in front of the one that the pattern leaves open.
			before, _, _ := strings.Cut(name, "*")
			name = path.Dir(before + "x")
		}
		if !f.ReadOnly && projectPath(name) {
			paths = append(paths, name)
		}
	}
	slices.Sort(paths)
	tree, err := r.tree(ctx, slices.Compact(paths))
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tree))
	for name, b := range tree {
		if b.regular {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	out := []File{}
	seen := map[string]bool{}
	count := map[Kind]int{}
	add := func(id ID, name string, exists bool) {
		if !seen[id.String()] && count[id.Kind] < projectMaxFiles {
			seen[id.String()] = true
			count[id.Kind]++
			out = append(out, File{ID: id.String(), Path: name, Exists: exists})
		}
	}
	for _, f := range r.layout {
		kind := Kind(f.Kind)
		switch {
		case f.ReadOnly:
		case kind == KindInstructions || kind == KindSettings || kind == KindMCP:
			candidates := projectCandidates(r.layout, ID{Kind: kind})
			if len(candidates) == 0 {
				continue
			}
			at := slices.IndexFunc(candidates, func(c string) bool { return tree[c].regular })
			add(ID{Kind: kind}, candidates[max(at, 0)], at >= 0)
		case f.Pattern:
			prefix, suffix, ok := strings.Cut(f.Path, "*")
			if !ok {
				continue
			}
			for _, name := range names {
				rest, ok1 := strings.CutPrefix(name, prefix)
				middle, ok2 := strings.CutSuffix(rest, suffix)
				if !ok1 || !ok2 {
					continue
				}
				if id, err := ParseID(string(kind) + ":" + middle); err == nil {
					add(id, name, true)
				}
			}
		}
	}
	return out, nil
}

func (p *projectStore) read(ctx context.Context, t Target, file ID) (string, string, error) {
	p.tidy(ctx, t.ProjectID)
	r, err := p.open(ctx, t)
	if err != nil {
		return "", "", err
	}
	_, blob, err := r.locate(ctx, file)
	if err != nil {
		return "", "", err
	}
	if blob == nil {
		return "", projectMissingEtag, nil
	}
	content, err := r.content(ctx, *blob)
	if err != nil {
		return "", "", err
	}
	return content, blob.oid, nil
}

func (p *projectStore) write(ctx context.Context, t Target, file ID, content string, ifMatch *string) (Written, error) {
	if len(content) > projectMaxFile {
		return Written{}, errProjectTooLarge
	}
	return p.change(ctx, t, file, &content, ifMatch)
}

func (p *projectStore) remove(ctx context.Context, t Target, file ID) (*string, error) {
	if file.Name == "" {
		return nil, errProjectKeep
	}
	w, err := p.change(ctx, t, file, nil, nil)
	return w.LandingID, err
}

// projectStem is the part of a branch name that says which file the branch changes.
func projectStem(file ID) string {
	return strings.Replace(file.String(), ":", "-", 1)
}

// pending returns the id of the landing that is still changing the file of stem, or "".
func (p *projectStore) pending(ctx context.Context, projectID, stem string) (string, error) {
	rows, err := p.cfg.DB.QueryContext(ctx, `SELECT l.id, COALESCE(s.branch, '') FROM landings l
		JOIN sessions s ON s.id = l.session_id
		WHERE l.project_id = ? AND s.end_reason = ? AND l.state NOT IN ('landed', 'cancelled')
		ORDER BY l.created_at, l.id`, projectID, session.EndReasonConfiguration)
	if err != nil {
		return "", fmt.Errorf("agentconfig: look for a landing: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, branch string
		if err := rows.Scan(&id, &branch); err != nil {
			return "", fmt.Errorf("agentconfig: look for a landing: %w", err)
		}
		rest := strings.TrimPrefix(branch, projectBranchPrefix)
		if i := strings.LastIndexByte(rest, '-'); i >= 0 && rest[:i] == stem {
			return id, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("agentconfig: look for a landing: %w", err)
	}
	return "", nil
}

// change commits content, or the deletion of file when content is nil, and hands the commit
// to landing.
func (p *projectStore) change(ctx context.Context, t Target, file ID, content, ifMatch *string) (Written, error) {
	// Without the worker a commit would wait in the queue for ever.
	if p.cfg.Landings == nil || !p.cfg.Features.On(feature.Landing) {
		return Written{}, errProjectNoLanding
	}
	defer p.lock(t.ProjectID)()
	p.clean(ctx, t.ProjectID)

	r, err := p.open(ctx, t)
	if err != nil {
		return Written{}, err
	}
	name, blob, err := r.locate(ctx, file)
	if err != nil {
		return Written{}, err
	}
	id, err := p.pending(ctx, t.ProjectID, projectStem(file))
	if err != nil {
		return Written{}, err
	}
	if id != "" {
		return Written{}, &rpc.Error{Code: serverError, DataCode: "conflict",
			Message: "A change of this file is still landing. Landing: " + id}
	}
	etag := projectMissingEtag
	if blob != nil {
		etag = blob.oid
	}
	if ifMatch != nil && *ifMatch != etag {
		return Written{}, errProjectChanged
	}
	if content == nil && blob == nil {
		return Written{}, errProjectNoFile
	}
	var previous string
	if blob != nil {
		if !blob.regular {
			return Written{}, errProjectNotFile
		}
		if content != nil {
			if previous, err = r.content(ctx, *blob); err != nil {
				return Written{}, err
			}
		}
	}
	var findings Findings
	if content != nil {
		if findings, err = Validate(file, agent.ScopeProject, previous, *content); err != nil {
			return Written{}, err
		}
		if blob != nil && previous == *content {
			return Written{Etag: etag}, nil // nothing to commit, so nothing to land
		}
	}

	tree, branch, err := p.addTree(ctx, r, projectStem(file))
	if err != nil {
		return Written{}, err
	}
	// A caller that gives up must not leave a worktree or a row without its landing.
	keep := false
	defer func() {
		if keep {
			return
		}
		if err := p.removeTree(context.WithoutCancel(ctx), r.runner, r.dir, r.id, tree, branch); err != nil {
			p.cfg.Logger.Warn("a configuration worktree was not removed", "project_id", r.id, "error", err)
		}
	}()

	if err := projectEdit(tree, name, content); err != nil {
		return Written{}, err
	}
	message := "Update " + string(file.Kind)
	if file.Name != "" {
		message += " " + file.Name
	}
	made, err := p.commit(ctx, r, t.MemberID, tree, name, message)
	if err != nil {
		return Written{}, err
	}
	if !made {
		return Written{Etag: etag}, nil // git stores the same content as before
	}
	var written Written
	if content != nil {
		if written.Etag, err = r.runner.RevParse(ctx, tree, "--verify", "HEAD:"+name); err != nil {
			return Written{}, err
		}
	}

	l, err := p.enqueue(context.WithoutCancel(ctx), r, t, tree, branch)
	if err != nil {
		return Written{}, err
	}
	keep = true
	written.LandingID = &l.ID
	if slices.Contains(findings.Changed, "hooks") && p.cfg.Audit != nil {
		if err := p.cfg.Audit.Record(context.WithoutCancel(ctx), audit.Entry{
			MemberID: t.MemberID, Action: "agent.config", Target: file.String(),
			Detail: map[string]string{"project_id": r.id, "changed": "hooks"},
		}); err != nil {
			p.cfg.Logger.Error("a change of hooks was not written to the audit log", "landing_id", l.ID, "error", err)
		}
	}
	return written, nil
}

// addTree makes a worktree with a new branch config/<stem>-<4 hex> at the default branch.
func (p *projectStore) addTree(ctx context.Context, r projectRepo, stem string) (dir, branch string, err error) {
	if !filepath.IsLocal(r.id) || strings.ContainsAny(r.id, `/\`) || r.id == "." {
		return "", "", errors.New("agentconfig: the project id is not valid")
	}
	root := filepath.Join(p.cfg.DataDir, projectWorktrees, r.id)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", "", err
	}
	// git records real paths, so the tree is named by its real path too.
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return "", "", err
	}
	for range projectAttempts {
		var b [2]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", "", err
		}
		unique := stem + "-" + hex.EncodeToString(b[:])
		branch = projectBranchPrefix + unique
		dir = filepath.Join(root, "config-"+unique)
		if _, err := os.Lstat(dir); !errors.Is(err, iofs.ErrNotExist) {
			continue
		}
		_, err := r.runner.RevParse(ctx, r.dir, "--verify", "--quiet", "refs/heads/"+branch)
		if err == nil {
			continue // the branch exists
		}
		if _, none := errors.AsType[*git.Error](err); !none {
			return "", "", err
		}
		if _, err := r.runner.Run(ctx, git.Cmd{Dir: r.dir, Sub: "worktree",
			Args: []string{"add", "-b", branch, dir, r.head}}); err != nil {
			if rerr := p.removeTree(context.WithoutCancel(ctx), r.runner, r.dir, r.id, dir, branch); rerr != nil {
				p.cfg.Logger.Warn("a configuration worktree was not removed", "project_id", r.id, "error", rerr)
			}
			return "", "", err
		}
		return dir, branch, nil
	}
	return "", "", errors.New("agentconfig: no free branch name was found")
}

// projectEdit writes content to name below the worktree tree, or removes the file when
// content is nil. It follows no link.
func projectEdit(tree, name string, content *string) error {
	root, err := confine.OpenRoot(tree)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		dir := strings.Join(parts[:i], "/")
		fi, err := root.Lstat(dir)
		switch {
		case errors.Is(err, iofs.ErrNotExist):
			if err := root.Mkdir(dir, 0o755); err != nil {
				return err
			}
		case err != nil || !fi.IsDir():
			return errProjectNotFile
		}
	}
	mode := iofs.FileMode(0o644)
	fi, err := root.Lstat(name)
	switch {
	case errors.Is(err, iofs.ErrNotExist):
	case err != nil || !fi.Mode().IsRegular():
		return errProjectNotFile
	default:
		mode = fi.Mode().Perm()
		if err := root.Remove(name); err != nil {
			return err
		}
	}
	if content == nil {
		return nil
	}
	f, err := root.Create(name, mode)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(*content)
	return errors.Join(werr, f.Close())
}

// commit commits the change of name in tree as the member. made is false when git sees no
// change. The repository's hooks do not run.
func (p *projectStore) commit(ctx context.Context, r projectRepo, memberID, tree, name, message string) (made bool, err error) {
	author, email, err := p.cfg.Git.Identity(ctx, memberID)
	if err != nil {
		return false, err
	}
	res, err := r.runner.Run(ctx, git.Cmd{Dir: tree, Sub: "add", Args: []string{"-A", "--", ":(literal)" + name}})
	if err != nil {
		if strings.Contains(string(res.Stderr), "ignored by one of your .gitignore") {
			return false, errProjectIgnored
		}
		return false, err
	}
	_, err = r.runner.Run(ctx, git.Cmd{Dir: tree, Sub: "diff", Args: []string{"--cached", "--quiet", "--no-ext-diff"}, ReadOnly: true})
	if err == nil {
		return false, nil
	}
	if gitErr, ok := errors.AsType[*git.Error](err); !ok || gitErr.ExitCode != 1 {
		return false, err
	}
	_, err = r.runner.Run(ctx, git.Cmd{Dir: tree, Sub: "commit",
		Args:   []string{"-q", "--no-gpg-sign", "--no-verify", "-F", "-"},
		Author: &git.Signature{Name: author, Email: email},
		Stdin:  []byte(message),
	})
	return err == nil, err
}

// projectSessionID returns a random UUID, the form of a session's id.
func projectSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("agentconfig: make an id: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

// enqueue stores the session row that a landing has to name and hands it to landing. The row
// never had an agent, and no session.updated is sent for it.
func (p *projectStore) enqueue(ctx context.Context, r projectRepo, t Target, tree, branch string) (landing.Landing, error) {
	id, err := projectSessionID()
	if err != nil {
		return landing.Landing{}, err
	}
	var base string
	if err := p.cfg.DB.QueryRowContext(ctx, `SELECT default_branch FROM projects WHERE id = ?`, r.id).Scan(&base); err != nil {
		return landing.Landing{}, fmt.Errorf("agentconfig: read the project: %w", err)
	}
	now := p.cfg.Clock.Now().UnixMilli()
	if _, err := p.cfg.DB.ExecContext(ctx, `INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir,
			isolated, branch, base_branch, base_commit, created_at, updated_at, ended_at, end_reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)`,
		id, r.id, t.MemberID, t.Agent.ID(), projectSessionName, string(session.StateEnded), tree,
		branch, base, r.head, now, now, now, session.EndReasonConfiguration); err != nil {
		return landing.Landing{}, fmt.Errorf("agentconfig: store the row of a landing: %w", err)
	}
	l, err := p.cfg.Landings.Enqueue(ctx, id, t.MemberID)
	if err != nil {
		if _, derr := p.cfg.DB.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id); derr != nil {
			p.cfg.Logger.Warn("the row of a refused landing was not removed", "session_id", id, "error", derr)
		}
		return landing.Landing{}, err
	}
	return l, nil
}

// landed cleans up after a configuration entry has landed.
func (p *projectStore) landed(ctx context.Context, l landing.Landing) {
	if !p.cfg.Features.On(feature.AgentConfig) {
		return
	}
	var reason string
	err := p.cfg.DB.QueryRowContext(ctx, `SELECT COALESCE(end_reason, '') FROM sessions WHERE id = ?`, l.SessionID).Scan(&reason)
	if err != nil {
		p.cfg.Logger.Warn("the session of a landing was not read", "landing_id", l.ID, "error", err)
		return
	}
	if reason == session.EndReasonConfiguration {
		p.tidy(ctx, l.ProjectID)
	}
}

func (p *projectStore) tidy(ctx context.Context, projectID string) {
	defer p.lock(projectID)()
	p.clean(ctx, projectID)
}

// projectLeft is what a finished configuration entry may still have on disk.
type projectLeft struct {
	landingID, tree, branch, memberID, repo string
}

// clean removes the worktrees and branches of the project's configuration entries that are
// landed or cancelled. The caller holds the project's lock. A failure is logged, and the next
// call tries again.
func (p *projectStore) clean(ctx context.Context, projectID string) {
	ctx = context.WithoutCancel(ctx)
	if err := p.cleanProject(ctx, projectID); err != nil {
		p.cfg.Logger.Warn("configuration worktrees were not cleaned up", "project_id", projectID, "error", err)
	}
}

func (p *projectStore) finished(ctx context.Context, projectID string) ([]projectLeft, error) {
	rows, err := p.cfg.DB.QueryContext(ctx, `SELECT l.id, s.workdir, COALESCE(s.branch, ''), s.member_id, p.path
		FROM landings l JOIN sessions s ON s.id = l.session_id JOIN projects p ON p.id = l.project_id
		WHERE l.project_id = ? AND s.end_reason = ? AND l.state IN ('landed', 'cancelled')`,
		projectID, session.EndReasonConfiguration)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []projectLeft
	for rows.Next() {
		var e projectLeft
		if err := rows.Scan(&e.landingID, &e.tree, &e.branch, &e.memberID, &e.repo); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (p *projectStore) cleanProject(ctx context.Context, projectID string) error {
	entries, err := p.finished(ctx, projectID)
	if err != nil || len(entries) == 0 {
		return err
	}
	runner, err := p.cfg.Git.Runner(ctx, entries[0].memberID)
	if err != nil {
		return err
	}
	res, err := runner.Run(ctx, git.Cmd{Dir: entries[0].repo, Sub: "for-each-ref", ReadOnly: true,
		Args: []string{"--format=%(refname)", "refs/heads/" + projectBranchPrefix}})
	if err != nil {
		return err
	}
	branches := strings.Fields(string(res.Stdout))
	for _, e := range entries {
		_, statErr := os.Lstat(e.tree)
		if errors.Is(statErr, iofs.ErrNotExist) && !slices.Contains(branches, "refs/heads/"+e.branch) {
			continue
		}
		// Read again directly before removing: a cancelled entry can have been retried.
		var state string
		if err := p.cfg.DB.QueryRowContext(ctx, `SELECT state FROM landings WHERE id = ?`, e.landingID).Scan(&state); err != nil {
			return err
		}
		if state != landing.StateLanded && state != landing.StateCancelled {
			continue
		}
		if err := p.removeTree(ctx, runner, e.repo, projectID, e.tree, e.branch); err != nil {
			p.cfg.Logger.Warn("a configuration worktree was not removed", "landing_id", e.landingID, "error", err)
		}
	}
	return nil
}

// removeTree removes a configuration worktree and its local branch. It refuses a folder that
// is not directly below the project's worktree folder and a branch that is not a
// configuration branch. No remote branch is touched.
func (p *projectStore) removeTree(ctx context.Context, runner *git.Runner, repo, projectID, dir, branch string) error {
	if !strings.HasPrefix(branch, projectBranchPrefix) || !filepath.IsAbs(dir) {
		return errors.New("agentconfig: not a configuration worktree")
	}
	root, err := os.Stat(filepath.Join(p.cfg.DataDir, projectWorktrees, projectID))
	if err != nil {
		return err
	}
	parent, err := os.Stat(filepath.Dir(filepath.Clean(dir)))
	if err != nil {
		return err
	}
	if !os.SameFile(root, parent) {
		return errors.New("agentconfig: not a configuration worktree")
	}
	args := []string{"prune"} // git forgets a folder that is gone
	switch fi, err := os.Lstat(dir); {
	case errors.Is(err, iofs.ErrNotExist):
	case err != nil:
		return err
	case !fi.IsDir():
		return errors.New("agentconfig: not a configuration worktree")
	default:
		args = []string{"remove", "--force", dir}
	}
	if _, err := runner.Run(ctx, git.Cmd{Dir: repo, Sub: "worktree", Args: args}); err != nil {
		return err
	}
	_, err = runner.RevParse(ctx, repo, "--verify", "--quiet", "refs/heads/"+branch)
	if _, none := errors.AsType[*git.Error](err); none {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = runner.Run(ctx, git.Cmd{Dir: repo, Sub: "branch", Args: []string{"-D", branch}})
	return err
}
