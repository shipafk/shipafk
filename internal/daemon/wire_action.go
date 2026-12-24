package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"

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
// behind the actions switch, serves the log channel and provides both. With the switch on it
// also marks the runs a restart cut off and starts the services that were running again.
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
	reg, ok := Lookup[*conn.Registry](d)
	if !ok {
		return errors.New("daemon: the action module needs the connection registry")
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
	registerBusy(d, services.KeepsUp)
	actions.Register(router)
	services.Register(router)
	if err := reg.HandleChannel("log", runLogChannel(db, actions)); err != nil {
		return err
	}
	// Both do nothing with the actions switch off. Neither may fail the start.
	if err := actions.Recover(context.Background()); err != nil {
		d.Log.Warn("action runs not recovered", "error_type", fmt.Sprintf("%T", err))
	}
	// With the db switch on the database module starts them again, once the services have
	// their databases.
	if features.On(feature.Actions) && !features.On(feature.DB) {
		resumeServices(d, services)
	}
	return errors.Join(Provide(d, actions), Provide(d, services))
}

// resumeServices starts the services again in the background: the daemon must answer soon
// after its start. It is stopped before the services are.
func resumeServices(d *Deps, services *service.Service) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := services.Resume(ctx); err != nil && ctx.Err() == nil {
			d.Log.Warn("services not started again", "error_type", fmt.Sprintf("%T", err))
		}
	}()
	d.OnStop(func() error {
		cancel()
		<-done
		return nil
	})
}

// runLogChannel serves the "log" channel, whose ref is the id of a run. action.run and
// action.runs grant it. It sends the whole log and closes, or resets.
func runLogChannel(db *sql.DB, actions *action.Service) conn.ChannelHandler {
	return func(ctx context.Context, ch *conn.ServerChannel) {
		if sendRunLog(ctx, db, actions, ch.Ref(), ch) != nil {
			_ = ch.Reset()
			return
		}
		_ = ch.Close()
	}
}

// sendRunLog checks the access to the run's project again, as it is now, and writes the log.
func sendRunLog(ctx context.Context, db *sql.DB, actions *action.Service, runID string, w io.Writer) error {
	principal, ok := conn.PrincipalOf(ctx)
	if !ok {
		return errors.New("daemon: a log channel without a connection")
	}
	caller, ok := principal.(rpc.Caller)
	if !ok {
		return errors.New("daemon: a log channel without a member")
	}
	var projectID string
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM action_runs WHERE id = ?`, runID).Scan(&projectID); err != nil {
		return err
	}
	if err := rpc.ProjectAccess(principal, projectID); err != nil {
		return err
	}
	return actions.SendLog(ctx, caller.MemberID(), runID, w)
}
