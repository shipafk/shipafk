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

// lazyEnv hands the terminal manager the member environment the integration module provides
// (OrderIntegration, after this module). It looks the provider up at every spawn, so the
// module order does not matter; with no integration module a terminal gets no extra env.
type lazyEnv struct{ d *Deps }

func (l lazyEnv) Env(ctx context.Context, memberID string, kind terminal.Kind) ([]string, error) {
	p, ok := Lookup[terminal.EnvProvider](l.d)
	if !ok {
		return nil, nil
	}
	return p.Env(ctx, memberID, kind)
}

// terminalStopTimeout bounds the daemon stop while the terminals end (signal, grace, kill).
const terminalStopTimeout = 10 * time.Second

// initTerminal starts the terminal manager on the OS spawner (newSpawner, per OS file),
// registers the terminal.* methods on the router of the core module and the project and
// session scope resolvers that terminal.open needs, and serves the terminal data channel
// through the connection registry's channel hook.
func initTerminal(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	reg, ok3 := Lookup[*conn.Registry](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the terminal module needs the services of the core module")
	}
	m, err := terminal.New(terminal.Config{DB: db, Logger: d.Log, Spawner: newSpawner(), Env: lazyEnv{d}})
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
	svc := terminal.NewService(terminal.ServiceConfig{
		Manager: m, DB: db, Conn: conn.Identity, Grant: conn.Grant,
	})
	svc.Register(router)
	// The kind terminal.attach grants: each granted OPEN binds the attachment of its ref.
	if err := reg.HandleChannel("terminal", func(ctx context.Context, ch *conn.ServerChannel) {
		if errors.Is(svc.ServeChannel(ctx, ch.Ref(), ch), terminal.ErrNotGranted) {
			_ = ch.Reset()
		}
	}); err != nil {
		return err
	}
	return Provide(d, m)
}
