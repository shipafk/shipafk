package status_test

// F-29: what server.status counts as running.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/status"
	"github.com/shipafk/shipafk/internal/store"
)

func m32s12DB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	m32s12Exec(t, db, `INSERT INTO members (id, display_name, role, created_at) VALUES ('m1', 'Ada', 'owner', 0)`)
	m32s12Exec(t, db, `INSERT INTO projects (id, slug, name, path, default_branch, created_at)
		VALUES ('p1', 'one', 'One', '/tmp/one', 'main', 0)`)
	return db
}

func m32s12Exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func m32s12Session(t *testing.T, db *sql.DB, id, state string, endReason any) {
	t.Helper()
	m32s12Exec(t, db, `INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated,
		created_at, updated_at, end_reason) VALUES (?, 'p1', 'm1', 'claude-code', 'n', ?, '/tmp/one', 1, 0, 0, ?)`,
		id, state, endReason)
}

func m32s12Terminal(t *testing.T, db *sql.DB, id, kind, state string) {
	t.Helper()
	m32s12Exec(t, db, `INSERT INTO terminals (id, member_id, kind, title, cwd, cols, rows, state, created_at)
		VALUES (?, 'm1', ?, 't', '/tmp', 80, 24, ?, 0)`, id, kind, state)
}

func m32s12Counter(t *testing.T, cfg status.CounterConfig) *status.Counter {
	t.Helper()
	cfg.HiddenEndReason = session.EndReasonConfiguration
	cfg.Logger = slog.New(slog.DiscardHandler)
	c := status.NewCounter(cfg)
	t.Cleanup(c.Close)
	return c
}

func m32s12Running(t *testing.T, c *status.Counter) status.Running {
	t.Helper()
	r, ok := c.Running(context.Background())
	if !ok {
		t.Fatal("Running is not known")
	}
	return r
}

func m32s12Wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestF29_runningCountsSessionsByState(t *testing.T) {
	for state, want := range map[string]int{
		"starting": 1, "working": 1, "awaiting_approval": 1, "awaiting_input": 1,
		"parked": 0, "ended": 0, "failed": 0,
	} {
		t.Run(state, func(t *testing.T) {
			db := m32s12DB(t)
			m32s12Session(t, db, "s1", state, nil)
			if got := m32s12Running(t, m32s12Counter(t, status.CounterConfig{DB: db})).Sessions; got != want {
				t.Errorf("sessions = %d, want %d", got, want)
			}
		})
	}
}

func TestF29_runningLeavesOutTheHiddenConfigurationRows(t *testing.T) {
	db := m32s12DB(t)
	m32s12Session(t, db, "shown", "working", nil)
	for i, state := range []string{"starting", "working", "ended"} {
		m32s12Session(t, db, fmt.Sprint("hidden", i), state, session.EndReasonConfiguration)
	}
	if got := m32s12Running(t, m32s12Counter(t, status.CounterConfig{DB: db})).Sessions; got != 1 {
		t.Errorf("sessions = %d, want 1", got)
	}
}

func TestF29_runningCountsOnlyRunningShellTerminals(t *testing.T) {
	db := m32s12DB(t)
	m32s12Terminal(t, db, "t1", "shell", "running")
	m32s12Terminal(t, db, "t2", "shell", "running")
	m32s12Terminal(t, db, "t3", "shell", "exited")
	for i, kind := range []string{"agent", "login", "action", "service"} {
		m32s12Terminal(t, db, fmt.Sprint("other", i), kind, "running")
	}
	if got := m32s12Running(t, m32s12Counter(t, status.CounterConfig{DB: db})).Terminals; got != 2 {
		t.Errorf("terminals = %d, want 2", got)
	}
}

func TestF29_runningCountsServicesByState(t *testing.T) {
	for state, want := range map[string]int{"running": 1, "stopped": 0, "crashed": 0} {
		t.Run(state, func(t *testing.T) {
			db := m32s12DB(t)
			m32s12Exec(t, db, `INSERT INTO services (id, project_id, action_id, workdir, state)
				VALUES ('v1', 'p1', 'web', '/tmp/one', ?)`, state)
			if got := m32s12Running(t, m32s12Counter(t, status.CounterConfig{DB: db})).Services; got != want {
				t.Errorf("services = %d, want %d", got, want)
			}
		})
	}
}

func TestF29_runningWithoutAContainerProgramCountsNone(t *testing.T) {
	r := m32s12Running(t, m32s12Counter(t, status.CounterConfig{DB: m32s12DB(t)}))
	if r.Containers == nil || *r.Containers != 0 {
		t.Errorf("containers = %v, want 0", r.Containers)
	}
}

func TestF29_runningAsksForContainersAtMostEvery15Seconds(t *testing.T) {
	var asked atomic.Int32
	var fail atomic.Bool
	clk := clock.NewFake(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	c := m32s12Counter(t, status.CounterConfig{DB: m32s12DB(t), Clock: clk,
		Containers: func(context.Context) (int, error) {
			n := asked.Add(1)
			if fail.Load() {
				return 0, errors.New("failed")
			}
			return int(n) + 2, nil
		}})
	count := func() *int { return m32s12Running(t, c).Containers }
	m32s12Wait(t, "the first count", func() bool { v := count(); return v != nil && *v == 3 })
	clk.Advance(14 * time.Second)
	count()
	time.Sleep(50 * time.Millisecond)
	if n := asked.Load(); n != 1 {
		t.Fatalf("asked %d times within 15 s, want 1", n)
	}
	fail.Store(true)
	clk.Advance(time.Second)
	count()
	m32s12Wait(t, "the second count", func() bool { return asked.Load() == 2 })
	time.Sleep(50 * time.Millisecond)
	if v := count(); v == nil || *v != 3 {
		t.Errorf("containers after a failed count = %v, want the last count 3", v)
	}
}

func TestF29_aHangingContainerProgramDoesNotHoldUpTheStatus(t *testing.T) {
	var asked, ended atomic.Int32
	clk := clock.NewFake(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	c := m32s12Counter(t, status.CounterConfig{DB: m32s12DB(t), Clock: clk,
		Containers: func(ctx context.Context) (int, error) {
			asked.Add(1)
			<-ctx.Done()
			ended.Add(1)
			return 7, nil // too late: not taken
		}})
	for range 3 {
		start := time.Now()
		if v := m32s12Running(t, c).Containers; v != nil {
			t.Fatalf("containers = %d while the first count hangs, want null", *v)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("Running took %v", d)
		}
	}
	m32s12Wait(t, "the count and its limit", func() bool { return asked.Load() == 1 && clk.Pending() == 1 })
	clk.Advance(3 * time.Second)
	m32s12Wait(t, "the limit to end the count", func() bool { return ended.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	if v := m32s12Running(t, c).Containers; v != nil {
		t.Errorf("containers = %d after a count that took too long, want null", *v)
	}
}
