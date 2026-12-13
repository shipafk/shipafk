package daemon

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

func init() { Register(Module{Name: "terminal", Order: OrderTerminal, Init: initTerminal}) }

// terminalStopTimeout bounds the daemon stop while the terminals end (signal, grace, kill).
const terminalStopTimeout = 10 * time.Second

// initTerminal starts the terminal manager on the OS spawner (newSpawner, per OS file),
// registers the terminal.* methods on the router of the core module and the project and
// session scope resolvers that terminal.open needs.
func initTerminal(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the terminal module needs the services of the core module")
	}
	m, err := terminal.New(terminal.Config{DB: db, Logger: d.Log, Spawner: newSpawner()})
	if err != nil {
		return err
	}
	d.OnStop(func() error {
		ctx, cancel := context.WithTimeout(context.Background(), terminalStopTimeout)
		defer cancel()
		return m.Shutdown(ctx)
	})
	if _, err := m.Prune(context.Background()); err != nil {
		d.Log.Warn("terminal rows not pruned", "error", err)
	}
	router.SetResolver("project_id", func(ctx context.Context, id string) (rpc.Target, error) {
		var one int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, id).Scan(&one)
		return rpc.Target{ProjectID: id}, err
	})
	router.SetResolver("session_id", func(ctx context.Context, id string) (rpc.Target, error) {
		var project string
		err := db.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, id).Scan(&project)
		return rpc.Target{ProjectID: project, SessionID: id}, err
	})
	terminal.NewService(terminal.ServiceConfig{
		Manager: m, DB: db, Conn: connOf, Grant: conn.Grant,
	}).Register(router)
	return Provide(d, m)
}

// connOf names the connection of a handler context. conn hands every handler of one
// connection the same context value, so that value identifies the connection; outside a
// served connection there is none. The data-channel hook that will call
// terminal.Service.ServeChannel must pass that same handler context.
func connOf(ctx context.Context) any {
	if _, ok := conn.LinkOf(ctx); !ok {
		return nil
	}
	return ctx
}
