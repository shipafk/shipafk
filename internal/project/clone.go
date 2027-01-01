package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
)

// githubID is the integration id of the bundled GitHub manifest.
const githubID = "github"

// lfsWarning is the job message of a clone on a server without Git LFS.
const lfsWarning = "Git LFS is not installed on the server: files stored with LFS stay as pointer files."

var (
	errNoGitHub = &rpc.Error{Code: serverError, DataCode: "integration_missing", Message: "Connect GitHub first: it is not connected for you on this server."}
	errStopping = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "The server is stopping."}
	// repoRe is a GitHub owner/name; "." and ".." names are refused separately.
	repoRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.][A-Za-z0-9_.-]{0,99}$`)
)

// CloneConfig is what the github and url sources of project.create and github.repos.list
// need: the job registry that runs the clones and sends job.progress, the integration state
// (is GitHub connected for a member) and the manifests whose github env (GH_CONFIG_DIR and
// the GIT_CONFIG_* credential pairs) a member's gh and git run with, expanded against DataDir.
type CloneConfig struct {
	Jobs      *job.Registry
	State     *integration.Store
	Manifests func() []integration.Manifest
	DataDir   string
}

type cloner struct {
	s   *Service
	cfg CloneConfig
}

// EnableClone turns on the github and url sources and registers github.repos.list on r. It
// replaces the project.create handler of Register with one that sends adopt and empty on.
func (s *Service) EnableClone(r *rpc.Router, cfg CloneConfig) error {
	if cfg.Jobs == nil || cfg.State == nil || cfg.Manifests == nil {
		return errors.New("project: Jobs, State and Manifests are required to clone")
	}
	c := &cloner{s: s, cfg: cfg}
	r.Register("project.create", c.create)
	r.Register("github.repos.list", c.reposList)
	return nil
}

type cloneParams struct {
	Source string `json:"source"`
	URL    string `json:"url"`
	Repo   string `json:"repo"`
}

func (c *cloner) create(ctx context.Context, req *rpc.Request) (any, error) {
	var p cloneParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, invalid("The parameters are not valid for this method.")
	}
	if p.Source != "url" && p.Source != "github" {
		return c.s.createIn(ctx, req, c.cfg.DataDir)
	}
	caller, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errDenied
	}
	if p.Source == "github" {
		if !repoRe.MatchString(p.Repo) || strings.HasSuffix(p.Repo, "/.") || strings.HasSuffix(p.Repo, "/..") {
			return nil, invalid("The repository must be given as owner/name.")
		}
		env, err := c.memberEnv(ctx, caller.MemberID())
		if err != nil {
			return nil, err
		}
		return c.clone(ctx, caller.MemberID(), "https://github.com/"+p.Repo+".git", p.Source, env)
	}
	u, err := checkURL(p.URL)
	if err != nil {
		return nil, err
	}
	return c.clone(ctx, caller.MemberID(), u, p.Source, nil)
}

// checkURL refuses blanks and control characters anywhere, drops the userinfo of an https
// URL (a password or token never reaches git, a log, an error or the repository config) and
// applies the runner's scheme rules: https, ssh, git and scp-like only, no leading '-', no
// remote helper transport. The reason never repeats the URL.
func checkURL(raw string) (string, error) {
	if strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", invalid("The URL contains a space or a control character.")
	}
	u := stripUserinfo(raw)
	if err := git.ValidateURL(u); err != nil {
		return "", invalid("The URL is refused: " + strings.TrimPrefix(strings.TrimPrefix(err.Error(), git.ErrInvalidURL.Error()), ": ") + ".")
	}
	return u, nil
}

func stripUserinfo(raw string) string {
	const scheme = "https://"
	if len(raw) < len(scheme) || !strings.EqualFold(raw[:len(scheme)], scheme) {
		return raw
	}
	rest := raw[len(scheme):]
	auth, _, _ := strings.Cut(rest, "/")
	if i := strings.LastIndexByte(auth, '@'); i >= 0 {
		return raw[:len(scheme)] + rest[i+1:]
	}
	return raw
}

// repoName is the last path segment of a clone URL without .git, the base of the slug.
func repoName(u string) string {
	u = strings.TrimRight(u, "/")
	if i := strings.LastIndexAny(u, "/:"); i >= 0 {
		u = u[i+1:]
	}
	return strings.TrimSuffix(u, ".git")
}

// clone asks the remote for its default branch, claims a new folder <root>/<slug> and the
// project row, and starts the clone job. Only that folder, which this call created, and
// that row are ever removed, when the clone fails or the daemon stops. env is the member's
// github manifest env (GH_CONFIG_DIR and the credential helper) for these git processes
// only, nil for the url source.
func (c *cloner) clone(ctx context.Context, memberID, url, source string, env map[string]string) (any, error) {
	s := c.s
	// Looked at before the remote is asked, so that the answer comes at once, and again below.
	if err := s.room(ctx); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(s.cfg.WorkspaceRoot) {
		return nil, errNoRoot
	}
	if err := os.MkdirAll(s.cfg.WorkspaceRoot, 0o755); err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(s.cfg.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	remote, err := s.cfg.Git.LsRemoteSymrefEnv(ctx, root, url, env)
	if err != nil && !errors.Is(err, git.ErrNoHead) { // an empty remote has no default branch yet
		return nil, gitFailure(err)
	}

	s.create.Lock()
	if err := s.room(ctx); err != nil {
		s.create.Unlock()
		return nil, err
	}
	slug, dir, err := s.claim(ctx, root, repoName(url), true)
	if err != nil {
		s.create.Unlock()
		return nil, err
	}
	made, err := os.Lstat(dir)
	projectID := ""
	if err == nil {
		projectID, err = s.insert(ctx, slug, repoName(url), dir, remote.Branch, remoteAddress(url), false)
	}
	s.create.Unlock()
	if err != nil {
		_ = os.Remove(dir) // the empty folder claim just created
		return nil, err
	}
	discard := func() { c.discard(projectID, dir, made) }

	// Read the row back before the job starts: a clone that fails fast deletes it.
	pr, err := s.load(ctx, projectID)
	if err != nil {
		discard()
		return nil, err
	}
	jobID, err := c.cfg.Jobs.Start(memberID, func(jctx context.Context, report func(job.Update)) error {
		return c.run(jctx, report, git.CloneRequest{Dir: root, Name: slug, URL: url, Env: env}, discard)
	})
	if err != nil {
		discard()
		return nil, errStopping
	}
	s.log.Info("project created", "project_id", projectID, "source", source, "job_id", jobID)
	return created{Project: pr, JobID: &jobID}, nil
}

// run is the clone job: git clone --progress --recurse-submodules into the claimed folder.
func (c *cloner) run(ctx context.Context, report func(job.Update), req git.CloneRequest, discard func()) error {
	msg := ""
	if lfs, err := c.s.cfg.Git.HasLFS(ctx); err == nil && !lfs {
		msg = lfsWarning
	}
	report(job.Update{Phase: "Cloning", Message: msg})
	req.OnProgress = func(p git.Progress) {
		pct := p.Percent
		report(job.Update{Phase: p.Phase, Pct: &pct, Message: msg})
	}
	_, err := c.s.cfg.Git.Clone(ctx, req)
	if err != nil {
		discard()
		return err
	}
	report(job.Update{Phase: "Done", Message: msg})
	return nil
}

// discard removes the row and the folder of a failed clone. The folder is removed only
// while it is still the directory this clone created (same file, not a symlink).
func (c *cloner) discard(projectID, dir string, made os.FileInfo) {
	ctx := context.WithoutCancel(context.Background())
	if _, err := c.s.cfg.DB.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, projectID); err != nil {
		c.s.log.Error("removing the project row of a failed clone", "project_id", projectID, "err", err)
	}
	now, err := os.Lstat(dir)
	if err != nil || !now.IsDir() || !os.SameFile(made, now) {
		c.s.log.Warn("the folder of a failed clone was replaced; it is left in place", "project_id", projectID)
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		c.s.log.Error("removing the folder of a failed clone", "project_id", projectID, "err", err)
	}
}

// gitFailure answers a failed git command as '<cause>: <first stderr line>' (credentials
// stripped by the runner) with the nearest error code of the PROTOCOL table.
func gitFailure(err error) error {
	var ge *git.Error
	if !errors.As(err, &ge) {
		return err
	}
	code := "failed_precondition" // authentication and unknown
	switch ge.Cause {
	case git.CauseNotFound:
		code = "not_found"
	case git.CauseNetwork:
		code = "unavailable"
	case git.CauseDiskFull:
		code = "resource_exhausted"
	}
	return &rpc.Error{Code: serverError, DataCode: code, Message: ge.Error()}
}

// connected answers integration_missing unless the member's own GitHub row is connected
// (or connected and now failing its status check, as the member env treats it).
func (c *cloner) connected(ctx context.Context, memberID string) error {
	st, ok, err := c.cfg.State.Get(ctx, githubID, integration.ScopeMember, memberID)
	if err != nil {
		return fmt.Errorf("project: github state: %w", err)
	}
	if !ok || (st.Status != integration.StatusConnected && st.Status != integration.StatusError) {
		return errNoGitHub
	}
	return nil
}
