package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/db"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/service"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/vault"
)

func init() { Register(Module{Name: "db", Order: OrderDB, Init: initDB}) }

// initDB builds the database service, registers db.* behind the db switch and provides the
// service. With the switch on it also gives sessions, actions and services their databases,
// makes the passwords a source of the masker, takes over the containers an earlier daemon
// left running and, with the actions switch on, starts its services again. Its jobs end when
// the daemon stops.
func initDB(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	store, ok2 := Lookup[*sql.DB](d)
	notifier, ok3 := Lookup[rpc.Notifier](d)
	features, ok4 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the database module needs the services of the core module")
	}
	secrets, ok1 := Lookup[*vault.Vault](d)
	recorder, ok2 := Lookup[audit.Recorder](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the database module needs the vault and audit modules")
	}
	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: notifier, IDs: ids, Logger: d.Log})
	svc, err := db.New(db.Config{
		DB: store, Clock: clk, IDs: ids, Logger: d.Log, Features: features, Vault: secrets,
		Audit: recorder, Project: projectDir(store), Jobs: jobs, DataDir: d.Layout.Data,
	})
	if err != nil {
		stop()
		return err
	}
	// Stops run in reverse: the jobs end first, then the service.
	d.OnStop(svc.Close)
	d.OnStop(func() error { stop(); jobs.Wait(); return nil })
	registerBusy(d, jobs.Busy)
	svc.Register(router)
	if features.On(feature.DB) {
		injectDatabases(d, svc)
		// Here and not in the action module, so that no service starts without its database.
		if services, ok := Lookup[*service.Service](d); ok && features.On(feature.Actions) {
			resumeServices(d, services)
		}
		resumeDatabases(d, svc)
	}
	return Provide(d, svc)
}

// injected is the database service as sessions, actions and services use it. A first start makes a
// password, so the masker forgets what it was told before the variables are used.
type injected struct {
	*db.Service
	refresh func()
}

func (i injected) LocalEnv(ctx context.Context, projectID string) (map[string]string, error) {
	env, err := i.Service.LocalEnv(ctx, projectID)
	if len(env) > 0 {
		i.refresh()
	}
	return env, err
}

// injectDatabases connects the database service to the masker, the sessions, the actions and
// the services. All of them start before this module; one that is not there gets nothing.
func injectDatabases(d *Deps, svc *db.Service) {
	refresh := func() {}
	if masker, ok := Lookup[*redact.Masker](d); ok {
		refresh = func() {
			masker.SetSource("db", func(ctx context.Context, projectID, _ string) []string {
				return svc.Secrets(ctx, projectID)
			})
		}
		refresh()
	}
	databases := injected{Service: svc, refresh: refresh}
	if sessions, ok := Lookup[*session.Service](d); ok {
		sessions.SetDatabases(databases)
	}
	if actions, ok := Lookup[*action.Service](d); ok {
		actions.SetDatabases(databases)
	}
	if services, ok := Lookup[*service.Service](d); ok {
		services.SetDatabases(databases)
	}
}

// resumeDatabases puts the containers that still run under the idle stop, in the
// background: the daemon must answer soon after its start. It is stopped before the service
// is.
func resumeDatabases(d *Deps, svc *db.Service) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := svc.ResumeLocal(ctx); err != nil && ctx.Err() == nil {
			d.Log.Warn("local databases not taken over", "error_type", fmt.Sprintf("%T", err))
		}
	}()
	d.OnStop(func() error {
		cancel()
		<-done
		return nil
	})
}
