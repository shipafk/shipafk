package daemon

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/github"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

func init() { Register(Module{Name: "github", Order: OrderGitHub, Init: initGitHub}) }

// initGitHub builds the GitHub service, registers github.pr.* and github.runs.* behind the
// GitHub switch and provides the service. Only with the switch on is the landing mode "pr"
// registered and are pull requests watched.
func initGitHub(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	notifier, ok3 := Lookup[rpc.Notifier](d)
	features, ok4 := Lookup[*feature.Set](d)
	reg, ok5 := Lookup[*conn.Registry](d)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return errors.New("daemon: the github module needs the services of the core module")
	}
	repos, ok1 := Lookup[*gitops.Service](d)
	sessions, ok2 := Lookup[*session.Service](d)
	queue, ok3 := Lookup[*landing.Service](d)
	masker, ok4 := Lookup[*redact.Masker](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the github module needs the gitops, session and landing modules")
	}
	clk := clock.Real{}
	svc, err := github.New(github.Config{
		DB: db, Git: repos, Landing: queue, Sessions: sessions, Projects: githubProject(db),
		Env: githubEnv(d, integration.NewStore(db, clk)), Clock: clk, Logger: d.Log,
		Notifier: notifier, Features: features, Masker: masker, Devices: reg.OnlineDevices,
	})
	if err != nil {
		return err
	}
	// Stops run in reverse, so the watcher ends before the services it uses.
	d.OnStop(svc.Close)
	svc.Register(router)
	if features.On(feature.GitHub) {
		queue.RegisterMode(github.ModeName, svc.Mode())
		if err := svc.Start(); err != nil {
			return err
		}
	}
	return Provide(d, svc)
}

// githubProject reads what the GitHub service needs of a project.
func githubProject(db *sql.DB) github.ProjectLookup {
	return func(ctx context.Context, projectID string) (github.Project, error) {
		p := github.Project{ID: projectID}
		err := db.QueryRowContext(ctx, `SELECT path, COALESCE(remote_url, ''), default_branch, landing,
			archived_at IS NOT NULL FROM projects WHERE id = ?`, projectID).
			Scan(&p.Dir, &p.RemoteURL, &p.DefaultBranch, &p.Landing, &p.Archived)
		return p, err
	}
}
