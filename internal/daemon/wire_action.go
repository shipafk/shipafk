package daemon

import (
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/service"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

func init() { Register(Module{Name: "action", Order: OrderAction, Init: initAction}) }

// initAction builds the action and service services, registers action.* and service.*
// behind the actions switch and provides both. It starts no process.
func initAction(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	notifier, ok3 := Lookup[rpc.Notifier](d)
	features, ok4 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the action module needs the services of the core module")
	}
	terminals, ok1 := Lookup[*terminal.Manager](d)
	envs, ok2 := Lookup[*env.Service](d)
	repos, ok3 := Lookup[*gitops.Service](d)
	recorder, ok4 := Lookup[audit.Recorder](d)
	masker, ok5 := Lookup[*redact.Masker](d)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return errors.New("daemon: the action module needs the terminal, env, gitops, audit and session modules")
	}
	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	actions, err := action.New(action.Config{
		DB: db, Clock: clk, IDs: ids, Logger: d.Log, Features: features, Terminals: terminals,
		Env: envs, Git: repos, Audit: recorder, Project: projectDir(db), Notifier: notifier,
		Push: lazyPush{d}, Masker: masker, Grant: conn.Grant, DataDir: d.Layout.Data,
		// The checker is set by the proof module and read at each request.
		Proofs: router.ProofChecker,
		Manifests: func() []integration.Manifest {
			if svc, ok := Lookup[*integration.Service](d); ok {
				return svc.Manifests()
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	// Stops run in reverse: the services end first, then the runs, then the terminals.
	d.OnStop(actions.Close)
	services, err := service.New(service.Config{
		DB: db, Clock: clk, IDs: ids, Logger: d.Log, Features: features, Terminals: terminals,
		Env: envs, Git: repos, Audit: recorder, Actions: actions, Notifier: notifier,
	})
	if err != nil {
		return err
	}
	d.OnStop(services.Close)
	actions.Register(router)
	services.Register(router)
	return errors.Join(Provide(d, actions), Provide(d, services))
}
