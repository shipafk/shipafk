package status

// What runs on the server now (F-29): the running member of server.status. Sessions,
// terminals and services come from the database at every request; containers are counted in
// the background, because the container program can be slow.

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
)

const (
	containersEvery = 15 * time.Second // the container program is asked at most this often
	containersLimit = 3 * time.Second  // and has this long to answer
)

// CounterConfig configures a Counter. A nil Clock means clock.Real; a nil Logger means
// slog.Default().
type CounterConfig struct {
	DB     *sql.DB
	Clock  clock.Clock
	Logger *slog.Logger
	// HiddenEndReason is the end reason of session rows that are no session a member sees;
	// they are not counted.
	HiddenEndReason string
	// Containers counts the running containers of this product. It answers 0 without a
	// container program and must return when ctx ends. Nil counts 0.
	Containers func(ctx context.Context) (int, error)
}

// Counter is the RunningSource of a daemon.
type Counter struct {
	cfg    CounterConfig
	ctx    context.Context // of the container counts
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu         sync.Mutex
	containers *int // the last count; nil while there is none
	askedAt    time.Time
	asking     bool
	closed     bool
}

// NewCounter returns a Counter. Close ends what it runs.
func NewCounter(cfg CounterConfig) *Counter {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	c := &Counter{cfg: cfg}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	return c
}

// Running counts what runs. It never waits for the container program: containers is the
// last count, and the next one is started when it is due. False when the database cannot be
// read.
func (c *Counter) Running(ctx context.Context) (Running, bool) {
	var r Running
	err := c.cfg.DB.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM sessions WHERE state NOT IN ('parked', 'ended', 'failed')
			AND (end_reason IS NULL OR end_reason <> ?)),
		(SELECT count(*) FROM terminals WHERE kind = 'shell' AND state = 'running'),
		(SELECT count(*) FROM services WHERE state = 'running')`, c.cfg.HiddenEndReason).
		Scan(&r.Sessions, &r.Terminals, &r.Services)
	if err != nil {
		c.cfg.Logger.Warn("status: what runs was not counted", "error_type", fmt.Sprintf("%T", err))
		return Running{}, false
	}
	r.Containers = c.containerCount()
	return r, true
}

// containerCount returns a copy of the last count and starts the next one when it is due.
func (c *Counter) containerCount() *int {
	if c.cfg.Containers == nil {
		return new(int)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.cfg.Clock.Now()
	if !c.closed && !c.asking && (c.askedAt.IsZero() || now.Sub(c.askedAt) >= containersEvery) {
		c.asking, c.askedAt = true, now
		c.wg.Add(1)
		go c.ask()
	}
	if c.containers == nil {
		return nil
	}
	n := *c.containers
	return &n
}

// ask runs one count. A count that failed or took too long leaves the last one.
func (c *Counter) ask() {
	defer c.wg.Done()
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	limit := c.cfg.Clock.AfterFunc(containersLimit, cancel)
	defer limit.Stop()
	n, err := c.cfg.Containers(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asking = false
	if err == nil && ctx.Err() == nil {
		c.containers = &n
	}
}

// Close ends a running count and waits for it.
func (c *Counter) Close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.cancel()
	c.wg.Wait()
}
