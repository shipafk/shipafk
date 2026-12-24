package action

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	// rootMain is the root that names the project's main checkout.
	rootMain = "main"
	// kindTask is the kind of every action of an integration.
	kindTask = "task"
	// maxParamValue is the most bytes of one parameter value.
	maxParamValue = 4096
	// maxNamedKey is the most characters of a parameter key that an error repeats.
	maxNamedKey = 64
)

// Resolved is one action with everything that decides how and by whom it is run.
type Resolved struct {
	// ID is the id of the project file, or <integration>:<action>.
	ID, Label, Kind, Command string
	Args                     []string            // added to the command, each as its own argument
	Params                   []integration.Param // what an integration action takes (WithParams)
	Environment, EnvFile     string
	Shell                    string // the project file's shell, unresolved
	Port                     int
	Protected                bool // the environment is protected
	RequireCleanMain         bool
	KeepAlive                bool     // a service that keeps a hosted server up
	MinRole                  rpc.Role // of the environment; zero when it sets none
}

// Description is what the confirmation of a run shows.
type Description struct {
	Command, Environment, Branch, Commit string
}

// memberKey is the context key of the member that WithMember set.
type memberKey struct{}

// WithMember returns a context with which the catalogue counts that member's own connections
// too, and git fetches with that member's sign-in. The id comes from the caller of the request
// (rpc.Caller), never from RPC params.
func WithMember(ctx context.Context, memberID string) context.Context {
	return context.WithValue(gitops.WithMember(ctx, memberID), memberKey{}, memberID)
}

// memberOf is the member that WithMember set, and "" without one.
func memberOf(ctx context.Context) string {
	memberID, _ := ctx.Value(memberKey{}).(string)
	return memberID
}

// failed is a failed_precondition with its sentence.
func failed(message string) error {
	return &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: message}
}

// Catalogue returns the actions of the project file of the main checkout and of the
// connected integrations. The file of a session's worktree is never read, so that a session
// cannot take a protection away. An id of the project file wins over the same id of an
// integration.
func (s *Service) Catalogue(ctx context.Context, projectID string) ([]Resolved, error) {
	dir, err := s.cfg.Project(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This project does not exist."}
	}
	if err != nil {
		return nil, fmt.Errorf("action: the folder of the project: %w", err)
	}
	settings := project.LoadSettings(dir, s.log)

	own := []Resolved{}
	for _, a := range settings.Actions {
		r := Resolved{
			ID: a.ID, Label: a.Label, Kind: a.Kind, Command: a.Command, Environment: a.Environment,
			Shell: settings.Shell, Port: a.Port, RequireCleanMain: a.RequireCleanMain, KeepAlive: a.KeepAlive,
		}
		if e, ok := settings.Environments[a.Environment]; ok {
			r.EnvFile, r.Protected, r.MinRole = e.EnvFile, e.Protected, e.MinRole
		}
		own = append(own, r)
	}

	connected, err := s.connected(ctx)
	if err != nil {
		return nil, err
	}
	var added []Resolved
	for _, m := range connected {
		for _, a := range m.Actions {
			added = append(added, Resolved{
				ID: m.ID + ":" + a.ID, Label: a.Label, Kind: kindTask, Command: a.Command,
				Params: slices.Clone(a.Params), Shell: settings.Shell,
			})
		}
	}
	return merge(own, added), nil
}

// merge appends to own, the actions of the project file, those of added whose id is not
// taken yet.
func merge(own, added []Resolved) []Resolved {
	taken := map[string]bool{}
	for _, r := range own {
		taken[r.ID] = true
	}
	for _, r := range added {
		if !taken[r.ID] {
			taken[r.ID] = true
			own = append(own, r)
		}
	}
	return own
}

// connected returns the integrations with actions that are connected for the whole server or
// for the member of ctx, sorted by id. No other member's connection counts. One whose status
// check fails now stays connected, as for the terminal environment.
func (s *Service) connected(ctx context.Context) ([]integration.Manifest, error) {
	if s.cfg.Manifests == nil {
		return nil, nil
	}
	all := slices.Clone(s.cfg.Manifests())
	slices.SortFunc(all, func(a, b integration.Manifest) int { return strings.Compare(a.ID, b.ID) })

	store := integration.NewStore(s.cfg.DB, s.cfg.Clock)
	serverID, err := store.ServerScopeID(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	memberID := memberOf(ctx)
	live := func(integrationID string, scope integration.Scope, scopeID string) (bool, error) {
		if scopeID == "" {
			return false, nil
		}
		st, ok, err := store.Get(ctx, integrationID, scope, scopeID)
		return ok && (st.Status == integration.StatusConnected || st.Status == integration.StatusError), err
	}

	var out []integration.Manifest
	for _, m := range all {
		if len(m.Actions) == 0 {
			continue
		}
		on, err := live(m.ID, integration.ScopeServer, serverID)
		if err == nil && !on {
			on, err = live(m.ID, integration.ScopeMember, memberID)
		}
		if err != nil {
			return nil, err
		}
		if on {
			out = append(out, m)
		}
	}
	return out, nil
}

// Resolve returns one action of the catalogue.
func (s *Service) Resolve(ctx context.Context, projectID, actionID string) (Resolved, error) {
	all, err := s.Catalogue(ctx, projectID)
	if err != nil {
		return Resolved{}, err
	}
	i := slices.IndexFunc(all, func(r Resolved) bool { return r.ID == actionID })
	if i < 0 {
		return Resolved{}, &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This action does not exist."}
	}
	return all[i], nil
}

// WithParams returns a copy of r whose Args carry values, in the order the action declares
// its parameters: the flag, when there is one, as its own argument, and then the prefix and
// the value as one argument. A parameter without a value is left out, but one with a prefix
// needs a value. A value is never made part of the command, and no error repeats one.
func WithParams(r Resolved, values map[string]string) (Resolved, error) {
	refuse := func(key, problem string) (Resolved, error) {
		if runes := []rune(key); len(runes) > maxNamedKey {
			key = string(runes[:maxNamedKey])
		}
		return Resolved{}, &rpc.Error{Code: -32000, DataCode: "invalid_argument",
			Message: fmt.Sprintf("The parameter %q %s.", key, problem)}
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if !slices.ContainsFunc(r.Params, func(p integration.Param) bool { return p.Key == key }) {
			return refuse(key, "is not one that this action takes")
		}
	}
	var args []string
	for _, p := range r.Params {
		v := values[p.Key]
		switch {
		case v == "" && p.Prefix != "":
			return refuse(p.Key, "needs a value")
		case v == "":
			continue
		case strings.ContainsAny(v, "\x00\r\n"):
			return refuse(p.Key, "has a line break or a NUL character")
		case len(v) > maxParamValue:
			return refuse(p.Key, "is too long")
		case strings.HasPrefix(v, "-"):
			return refuse(p.Key, "must not start with a hyphen")
		}
		if p.Flag != "" {
			args = append(args, p.Flag)
		}
		args = append(args, p.Prefix+v)
	}
	r.Args = args
	return r, nil
}

// Protected refuses a caller of the role role who may not run r. The role that is needed is
// the environment's min_role, else admin for a protected environment, else member, and never
// below member.
func Protected(r Resolved, role rpc.Role) error {
	need := r.MinRole
	if need == 0 && r.Protected {
		need = rpc.RoleAdmin
	}
	need = max(need, rpc.RoleMember)
	if role >= need {
		return nil
	}
	return &rpc.Error{Code: -32000, DataCode: "permission_denied", RequiredRole: need.String(), Message: "Your role cannot run this action."}
}

// CheckCleanMain refuses a root that is not the main checkout, on the default branch, clean
// and up to date with its remote, naming the problem. It fetches from origin with the sign-in
// of the member of ctx and changes no file and no branch.
func (s *Service) CheckCleanMain(ctx context.Context, projectID, root string) error {
	r, err := s.cfg.Git.Resolve(ctx, projectID, root)
	if err != nil {
		return err
	}
	if root != rootMain {
		return failed("This action runs only from the main checkout.")
	}
	var def string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT default_branch FROM projects WHERE id = ?`, projectID).Scan(&def); err != nil {
		return fmt.Errorf("action: the default branch of the project: %w", err)
	}
	// Without a member this runner has no sign-in: only the server's own access.
	runner, err := s.cfg.Git.Runner(ctx, memberOf(ctx))
	if err != nil {
		return err
	}
	branch, err := headBranch(ctx, runner, r.Dir)
	if err != nil {
		return err
	}
	if branch == "" {
		return failed("The main checkout has a detached head, so check out the default branch first.")
	}
	if branch != def {
		return failed(fmt.Sprintf("The main checkout is on the branch %q and not on the default branch %q.", branch, def))
	}
	clean, err := s.cfg.Git.Clean(ctx, r.Dir)
	if err != nil {
		return err
	}
	if !clean {
		return failed("The main checkout has uncommitted changes, so commit or discard them first.")
	}
	return checkNotBehind(ctx, runner, r.Dir, branch)
}

// checkNotBehind fetches from origin and refuses a branch that lacks commits of the branch it
// follows there, or of the one with the same name. A project without origin, or a branch that
// origin does not have, has nothing to be behind.
func checkNotBehind(ctx context.Context, runner *git.Runner, dir, branch string) error {
	res, err := runner.Run(ctx, git.Cmd{Dir: dir, Sub: "remote", ReadOnly: true})
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(string(res.Stdout)), "origin") {
		return nil
	}
	if _, err := runner.Run(ctx, git.Cmd{Dir: dir, Sub: "fetch",
		Args: []string{"--prune", "--no-tags", "--no-prune-tags", "--no-recurse-submodules", "origin"}}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// What git or the remote said is left out: it may name the remote's address.
		return failed("The remote could not be fetched, so it is not known whether the default branch is up to date.")
	}

	const remotes = "refs/remotes/origin/"
	var gitErr *git.Error
	target, err := runner.RevParse(ctx, dir, "--symbolic-full-name", branch+"@{upstream}")
	if err != nil && !errors.As(err, &gitErr) {
		return err
	}
	if err != nil || !strings.HasPrefix(target, remotes) {
		target = remotes + branch
	}
	_, err = runner.RevParse(ctx, dir, "--verify", "--quiet", target)
	if errors.As(err, &gitErr) && gitErr.ExitCode == 1 {
		return nil
	}
	if err != nil {
		return err
	}
	res, err = runner.Run(ctx, git.Cmd{Dir: dir, Sub: "rev-list", ReadOnly: true,
		Args: []string{"--count", "refs/heads/" + branch + ".." + target, "--"}})
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(res.Stdout)) != "0" {
		return failed("The default branch is behind its remote, so pull first.")
	}
	return nil
}

// headBranch is the branch HEAD points to, which may not have a commit yet, and "" for a
// detached head.
func headBranch(ctx context.Context, runner *git.Runner, dir string) (string, error) {
	branch, err := runner.SymbolicRef(ctx, dir)
	var gitErr *git.Error
	if errors.As(err, &gitErr) {
		// A folder that git cannot read fails here too, and so does the next command.
		if _, err := runner.RevParse(ctx, dir, "--git-dir"); err != nil {
			return "", err
		}
		return "", nil
	}
	return branch, err
}

// Describe returns the exact command, environment, branch and commit a run of the action in
// root would use. The command is the catalogue's, without parameter values. The branch is ""
// for a detached head, and the commit is "" before the first one.
func (s *Service) Describe(ctx context.Context, projectID, actionID, root string) (Description, error) {
	a, err := s.Resolve(ctx, projectID, actionID)
	if err != nil {
		return Description{}, err
	}
	r, err := s.cfg.Git.Resolve(ctx, projectID, root)
	if err != nil {
		return Description{}, err
	}
	runner, err := s.cfg.Git.Runner(ctx, memberOf(ctx))
	if err != nil {
		return Description{}, err
	}
	branch, err := headBranch(ctx, runner, r.Dir)
	if err != nil {
		return Description{}, err
	}
	commit, err := runner.RevParse(ctx, r.Dir, "-q", "--verify", "HEAD")
	var gitErr *git.Error
	if errors.As(err, &gitErr) && gitErr.ExitCode == 1 {
		commit, err = "", nil
	}
	if err != nil {
		return Description{}, err
	}
	return Description{Command: a.Command, Environment: a.Environment, Branch: branch, Commit: commit}, nil
}

// CheckUnchanged refuses a run when what Describe returns now differs from shown, which is
// what the person confirmed.
func (s *Service) CheckUnchanged(ctx context.Context, projectID, actionID, root string, shown Description) error {
	now, err := s.Describe(ctx, projectID, actionID, root)
	if err != nil {
		return err
	}
	var what string
	switch {
	case now.Command != shown.Command:
		what = "command"
	case now.Environment != shown.Environment:
		what = "environment"
	case now.Branch != shown.Branch:
		what = "branch"
	case now.Commit != shown.Commit:
		what = "commit"
	default:
		return nil
	}
	return failed("The " + what + " changed after you confirmed, so check it and confirm again.")
}
