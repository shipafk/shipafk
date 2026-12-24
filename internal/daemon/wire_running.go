package daemon

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/db"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/status"
)

// The running counts need the database service, so they start just after it. The order is
// their own, so that OrderDB and OrderStatus keep naming one module each.
func init() { Register(Module{Name: "running", Order: OrderDB + 1, Init: initRunning}) }

// initRunning provides what server.status counts as running (F-29). Without the database
// module no container is counted.
func initRunning(d *Deps) error {
	store, ok := Lookup[*sql.DB](d)
	if !ok {
		return errors.New("daemon: the running module needs the services of the core module")
	}
	cfg := status.CounterConfig{DB: store, Logger: d.Log, HiddenEndReason: session.EndReasonConfiguration}
	if databases, ok := Lookup[*db.Service](d); ok {
		cfg.Containers = func(ctx context.Context) (int, error) { return databases.RunningContainers(ctx) }
	}
	counter := status.NewCounter(cfg)
	d.OnStop(func() error { counter.Close(); return nil })
	return Provide[status.RunningSource](d, counter)
}
