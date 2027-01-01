package daemon

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

func init() { Register(Module{Name: "project", Order: OrderProject, Init: initProject}) }

// initProject starts the projects service (F-10) with the workspace root and the hosted flag
// of config.json and the home folder of the daemon user, registers project.* and the
// project_id scope resolver on the core router, and provides the service so a later module
// can add archive callbacks (M4 ends the project's sessions). The terminal module
// (OrderTerminal, after this one) sets an equivalent project_id resolver (any projects row),
// which replaces this one without changing what it accepts. The clone sources (url, github)
// run as jobs that end when the daemon stops; the manifests come from the integration module
// (OrderIntegration, after this one), looked up per call.
func initProject(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	notifier, ok3 := Lookup[rpc.Notifier](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the project module needs the services of the core module")
	}
	home, herr := os.UserHomeDir()
	cfg, err := config.Load(d.Layout.Config)
	if errors.Is(err, fs.ErrNotExist) {
		cfg, err = config.Default(home), nil
		if herr != nil {
			cfg.WorkspaceRoot = ""
		}
	}
	if err != nil {
		return err
	}
	// Hooks and fsmonitor are off for every git this module runs, on top of the runner's
	// hardening: an adopted repository's own configuration must never start a program.
	runner, err := git.New(git.Options{Logger: d.Log, Config: []git.ConfigPair{
		{Key: "core.fsmonitor", Value: "false"},
		{Key: "core.hooksPath", Value: os.DevNull},
	}})
	if err != nil {
		return err
	}
	// The plan of a hosted server limits the active projects. The module that hears of it
	// from the control plane starts later, so it is looked up when a project is added.
	var limit func() (int, bool)
	if cfg.Hosted {
		limit = func() (int, bool) {
			if src, ok := Lookup[project.LimitSource](d); ok {
				return src.ProjectLimit()
			}
			return 0, false
		}
	}
	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	svc, err := project.New(project.Config{
		DB: db, Git: runner, Clock: clk, IDs: ids, Logger: d.Log,
		WorkspaceRoot: cfg.WorkspaceRoot, Hosted: cfg.Hosted, Home: home, Limit: limit,
		// The git module starts later, so its service is looked up when a commit is made.
		Identity: func(ctx context.Context, memberID string) (string, string, error) {
			repos, ok := Lookup[*gitops.Service](d)
			if !ok {
				return "", "", errors.New("daemon: the git module is not there")
			}
			return repos.Identity(ctx, memberID)
		},
	})
	if err != nil {
		return err
	}
	svc.Register(router)
	// The session module starts later, so its service is looked up when a project is
	// archived. With the sessions switch off it ends nothing.
	svc.OnArchive(func(ctx context.Context, projectID string) {
		if s, ok := Lookup[*session.Service](d); ok {
			s.EndProject(ctx, projectID)
		}
	})
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: notifier, IDs: ids, Logger: d.Log})
	filled := make(chan struct{})
	go func() {
		defer close(filled)
		if err := svc.FillRemotes(ctx); err != nil && ctx.Err() == nil {
			d.Log.Warn("the remotes of the projects were not read", "error", err)
		}
	}()
	d.OnStop(func() error { stop(); jobs.Wait(); <-filled; return nil })
	registerBusy(d, jobs.Busy)
	err = svc.EnableClone(router, project.CloneConfig{
		Jobs: jobs, State: integration.NewStore(db, clk), DataDir: d.Layout.Data,
		Manifests: func() []integration.Manifest {
			if s, ok := Lookup[*integration.Service](d); ok {
				return s.Manifests()
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	return Provide(d, svc)
}
