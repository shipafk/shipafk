package daemon

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/db"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/vault"
)

func init() { Register(Module{Name: "db", Order: OrderDB, Init: initDB}) }

// initDB builds the database service, registers db.* behind the db switch and provides the
// service. Its jobs end when the daemon stops.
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
	svc.Register(router)
	return Provide(d, svc)
}
