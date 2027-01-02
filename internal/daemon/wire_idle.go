package daemon

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

func init() { Register(IdleModule(clock.Real{})) }

// busyChecks holds what the modules registered with registerBusy.
type busyChecks struct {
	mu   sync.Mutex
	list []hosted.Check
}

// registerBusy adds what the idle stop of a hosted server asks before it stops. A module
// calls it from its Init.
func registerBusy(d *Deps, check func() (reason string, busy bool)) {
	checks, ok := Lookup[*busyChecks](d)
	if !ok {
		checks = &busyChecks{}
		// Modules start one after another, so nothing has provided it meanwhile.
		if err := Provide(d, checks); err != nil {
			d.Log.Error("idle stop: a check was not registered", "error", err)
			return
		}
	}
	checks.mu.Lock()
	defer checks.mu.Unlock()
	checks.list = append(checks.list, check)
}

// RegisteredChecks returns what the modules registered with registerBusy.
func RegisteredChecks(d *Deps) []hosted.Check {
	checks, ok := Lookup[*busyChecks](d)
	if !ok {
		return nil
	}
	checks.mu.Lock()
	defer checks.mu.Unlock()
	return slices.Clone(checks.list)
}

// DeviceCheck is busy while there is a connection, a pairing one included.
func DeviceCheck(connections func() int) hosted.Check {
	return func() (string, bool) {
		if connections() > 0 {
			return "a device is connected", true
		}
		return "", false
	}
}

// UploadCheck is busy while the bytes of an upload are being received.
func UploadCheck(receiving *atomic.Int64) hosted.Check {
	return func() (string, bool) {
		if receiving.Load() > 0 {
			return "an upload is running", true
		}
		return "", false
	}
}

// countCheck is busy while query counts a row, and when it cannot be run.
func countCheck(db *sql.DB, reason, query string, args func() []any) hosted.Check {
	return func() (string, bool) {
		var values []any
		if args != nil {
			values = args()
		}
		var n int
		if err := db.QueryRowContext(context.Background(), query, values...).Scan(&n); err != nil {
			return "the database cannot be read", true
		}
		if n > 0 {
			return reason, true
		}
		return "", false
	}
}

// approvalCheck is busy while a session waits for an approval that was asked for less than
// idle ago, also one that was left to the agent's terminal.
func approvalCheck(db *sql.DB, clk clock.Clock, idle time.Duration) hosted.Check {
	return countCheck(db, "a session waits for an approval", `SELECT count(*) FROM approvals a
		JOIN sessions s ON s.id = a.session_id WHERE s.state = 'awaiting_approval' AND a.created_at > ?`,
		func() []any { return []any{clk.Now().Add(-idle).UnixMilli()} })
}

func taskCheck(db *sql.DB) hosted.Check {
	return countCheck(db, "a task is running", `SELECT count(*) FROM action_runs WHERE state = 'running'`, nil)
}

// landingCheck is busy while a landing goes on by itself. One that waits for a person does
// not count, and neither does one queued behind such an entry in its project.
func landingCheck(db *sql.DB) hosted.Check {
	return countCheck(db, "a landing is running", `SELECT count(*) FROM landings l
		WHERE l.state IN ('rebasing', 'resolving', 'checking', 'pushing')
		OR (l.state = 'queued' AND NOT EXISTS (SELECT 1 FROM landings w
			WHERE w.project_id = l.project_id AND w.state IN ('conflict', 'awaiting_review')))`, nil)
}

// IdleModule stops a hosted server that nothing has needed for the idle time of
// config.json, measured on clk, or lets its machine freeze it (hosted.EnvAwakeFile). On a server that is not hosted, or with an idle time of 0,
// it does nothing. A running service keeps the server up only when it is marked keep-alive
// and runs in the main checkout; the action module registers that check.
func IdleModule(clk clock.Clock) Module {
	return Module{Name: "idle", Order: OrderIdle, Init: func(d *Deps) error {
		cfg, err := config.Load(d.Layout.Config)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		after := cfg.IdleStop()
		if !cfg.Hosted || after == 0 {
			return nil
		}
		db, ok1 := Lookup[*sql.DB](d)
		reg, ok2 := Lookup[*conn.Registry](d)
		features, ok3 := Lookup[*feature.Set](d)
		if !ok1 || !ok2 || !ok3 {
			return errors.New("daemon: the idle module needs the services of the core module")
		}

		own := []hosted.Check{DeviceCheck(reg.Len)}
		park := func(context.Context) error { return nil }
		resume := func() {}
		if sessions, ok := liveSessions(d); ok {
			own = append(own, sessions.Busy, approvalCheck(db, clk, after))
			park = func(ctx context.Context) error {
				_, err := sessions.Park(ctx)
				return err
			}
			resume = sessions.ResumeParked
		}
		if features.On(feature.Actions) {
			own = append(own, taskCheck(db))
		}
		if features.On(feature.Landing) {
			own = append(own, landingCheck(db))
		}

		var awake func() error
		if file := hosted.AwakeFile(); file != "" {
			awake = func() error { return hosted.TouchAwake(file) }
		}
		stop := hosted.Idle{
			Clock: clk, After: after, Log: d.Log,
			Checks: func() []hosted.Check { return append(slices.Clone(own), RegisteredChecks(d)...) },
			Block:  reg.Block, Unblock: reg.Unblock, Refused: reg.Refused,
			Park: park, Resume: resume, Exit: d.Exit, Awake: awake,
		}.Start()
		d.OnStop(func() error { stop(); return nil })
		return nil
	}}
}
