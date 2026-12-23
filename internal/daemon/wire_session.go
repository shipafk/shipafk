package daemon

import (
	"database/sql"
	"errors"
	"os"

	"github.com/shipafk/shipafk/internal/agentauth"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/hook"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/worktree"
)

func init() { Register(Module{Name: "session", Order: OrderSession, Init: initSession}) }

// initSession builds the worktree and session services, registers the session methods on
// the core router behind the sessions switch and provides both services. It starts and
// resumes nothing. The session_id scope resolver is the one the terminal module sets.
func initSession(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	notifier, ok3 := Lookup[rpc.Notifier](d)
	features, ok4 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the session module needs the services of the core module")
	}
	terminals, ok1 := Lookup[*terminal.Manager](d)
	auth, ok2 := Lookup[*agentauth.Service](d)
	hooks, ok3 := Lookup[*hook.Server](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the session module needs the terminal, agent and hook modules")
	}
	// Hooks and fsmonitor are off, as for the projects service: a repository's own
	// configuration must never start a program.
	runner, err := git.New(git.Options{Logger: d.Log, Config: []git.ConfigPair{
		{Key: "core.fsmonitor", Value: "false"},
		{Key: "core.hooksPath", Value: os.DevNull},
	}})
	if err != nil {
		return err
	}
	clk := clock.Real{}
	trees, err := worktree.New(worktree.Config{DB: db, Git: runner, Clock: clk, Logger: d.Log, DataDir: d.Layout.Data})
	if err != nil {
		return err
	}
	svc, err := session.New(session.Config{
		DB: db, Clock: clk, IDs: id.NewGenerator(clk.Now), Logger: d.Log, Notifier: notifier, Features: features,
		Terminals: terminals, Auth: auth, Hooks: hooks, Worktrees: trees, DataDir: d.Layout.Data,
	})
	if err != nil {
		return err
	}
	// Stops run in reverse, so the sessions end before the terminals they run in.
	d.OnStop(svc.Close)
	svc.Register(router)
	return errors.Join(Provide(d, svc), Provide(d, trees))
}
