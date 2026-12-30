package daemon

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

func init() { Register(Module{Name: "gitops", Order: OrderGitOps, Init: initGitOps}) }

// initGitOps starts the git service (F-18), registers git.* and member.profile.* on the core
// router behind the git switch and provides the service. Fetch, pull and push run as jobs
// that end when the daemon stops.
func initGitOps(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	notifier, ok3 := Lookup[rpc.Notifier](d)
	features, ok4 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the gitops module needs the services of the core module")
	}
	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: notifier, IDs: ids, Logger: d.Log})
	d.OnStop(func() error { stop(); jobs.Wait(); return nil })
	registerBusy(d, jobs.Busy)
	cfg := gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Logger: d.Log, Notifier: notifier,
		// Hooks and fsmonitor are off, as for the projects service: a repository's own
		// configuration must never start a program.
		Git: git.Options{Logger: d.Log, Config: []git.ConfigPair{
			{Key: "core.fsmonitor", Value: "false"},
			{Key: "core.hooksPath", Value: os.DevNull},
		}},
		Project: projectDir(db),
		Env:     githubEnv(d, integration.NewStore(db, clk)),
		// The sessions start after this module, so they are looked up when they are needed.
		Changes: func(ctx context.Context, projectID, root string, since *int64) (dir, from, to string, err error) {
			sessions, ok := Lookup[*session.Service](d)
			if !ok {
				return "", "", "", errors.New("daemon: there is no session service")
			}
			return sessions.Changes(ctx, projectID, root, since)
		},
	}
	// The fs module starts first and provides the writer whose trash git.discard uses.
	if wr, ok := Lookup[*fs.Writer](d); ok {
		cfg.Trash = wr.Trash
	}
	svc, err := gitops.New(cfg)
	if err != nil {
		return err
	}
	svc.Register(router, features)
	return Provide(d, svc)
}

// projectDir reads the folder of a project's main checkout.
func projectDir(db *sql.DB) gitops.ProjectLookup {
	return func(ctx context.Context, projectID string) (string, error) {
		var dir string
		err := db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir)
		return dir, err
	}
}

// githubEnv is the github manifest env of a member who has connected GitHub, and nothing for
// any other member. The manifests are looked up per call.
func githubEnv(d *Deps, state *integration.Store) gitops.EnvProvider {
	const githubID = "github"
	return func(ctx context.Context, memberID string) (map[string]string, error) {
		st, ok, err := state.Get(ctx, githubID, integration.ScopeMember, memberID)
		if err != nil {
			return nil, err
		}
		if !ok || (st.Status != integration.StatusConnected && st.Status != integration.StatusError) {
			return nil, nil
		}
		svc, ok := Lookup[*integration.Service](d)
		if !ok {
			return nil, nil
		}
		for _, m := range svc.Manifests() {
			if m.ID == githubID {
				return integration.ExpandEnv(d.Layout.Data, memberID, m.Env)
			}
		}
		return nil, nil
	}
}
