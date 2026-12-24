// Package job runs long operations of the daemon (clone, later db.export and git.fetch) as
// jobs and reports them with job.progress events (SPEC 6.3) to the devices of the member who
// started them.
package job

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

// DefaultInterval is the least time between two running events of one job.
const DefaultInterval = 250 * time.Millisecond

// ErrStopped is returned by Start once the daemon is stopping.
var ErrStopped = errors.New("job: the daemon is stopping")

// Config configures a Registry.
type Config struct {
	Notifier rpc.Notifier  // sends job.progress to the starting member's devices
	IDs      *id.Generator // job ids (ULIDs)
	Interval time.Duration // least time between two running events of one job; a default when zero
	Logger   *slog.Logger
}

// Update is one progress report of a running job.
type Update struct {
	Phase   string
	Pct     *int   // nil: no percentage
	Message string // "" is sent as null
}

// progress is the job.progress event of events.json.
type progress struct {
	JobID   string  `json:"job_id"`
	Phase   string  `json:"phase"`
	Pct     *int    `json:"pct"`
	Message *string `json:"message"`
	State   string  `json:"state"`
	Error   *string `json:"error"`
}

// Registry runs jobs until the context given to New ends.
type Registry struct {
	ctx context.Context
	cfg Config
	log *slog.Logger
	wg  sync.WaitGroup

	mu     sync.Mutex
	closed bool // Wait has begun: no job starts any more
	jobs   map[string]context.CancelFunc
}

// New returns a registry whose jobs are canceled when ctx (the daemon's lifetime) ends.
func New(ctx context.Context, cfg Config) *Registry {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Registry{ctx: ctx, cfg: cfg, log: log, jobs: map[string]context.CancelFunc{}}
}

// Start runs fn in a goroutine as a job of memberID and returns the job id. report sends
// rate-limited, coalesced running events; when fn returns the job ends succeeded (nil) or
// failed (the error text).
func (r *Registry) Start(memberID string, fn func(ctx context.Context, report func(Update)) error) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.ctx.Err() != nil {
		return "", ErrStopped
	}
	jobID := r.cfg.IDs.ULID()
	ctx, cancel := context.WithCancel(r.ctx)
	r.jobs[jobID] = cancel
	r.wg.Add(1)
	go r.run(ctx, cancel, jobID, memberID, fn)
	return jobID, nil
}

// Cancel cancels the context of a running job; false when no such job runs.
func (r *Registry) Cancel(jobID string) bool {
	r.mu.Lock()
	cancel, ok := r.jobs[jobID]
	r.mu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

// Busy says whether a job runs.
func (r *Registry) Busy() (reason string, busy bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.jobs) > 0 {
		return "a job is running", true
	}
	return "", false
}

// Wait blocks until every job goroutine has ended. Call it once the daemon's context has
// ended; no job starts after Wait has begun.
func (r *Registry) Wait() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.wg.Wait()
}

// sender rate-limits and coalesces the running events of one job: a report sends at once
// when the interval has passed, else it replaces the pending one, which a timer sends.
type sender struct {
	r        *Registry
	jobID    string
	to       rpc.Audience
	mu       sync.Mutex
	last     Update // the latest report, sent or not
	lastSent time.Time
	pending  bool
	timer    *time.Timer
	done     bool
}

func (r *Registry) run(ctx context.Context, cancel context.CancelFunc, jobID, memberID string, fn func(context.Context, func(Update)) error) {
	defer r.wg.Done()
	defer cancel()
	s := &sender{r: r, jobID: jobID, to: rpc.Audience{Kind: rpc.AudienceMember, MemberID: memberID}}
	err := fn(ctx, s.report)
	r.mu.Lock()
	delete(r.jobs, jobID) // before the final event, so Cancel of an ended job is false
	r.mu.Unlock()
	s.finish(err)
}

func (s *sender) report(u Update) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	s.last = u
	wait := s.r.cfg.Interval - time.Since(s.lastSent)
	if wait <= 0 {
		s.sendLocked("running", nil)
		return
	}
	s.pending = true
	if s.timer == nil {
		s.timer = time.AfterFunc(wait, s.flush)
	}
}

func (s *sender) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timer = nil
	if !s.done && s.pending {
		s.sendLocked("running", nil)
	}
}

// finish sends the one final event; a pending running event is dropped, the final one
// carries the latest phase and message.
func (s *sender) finish(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if err == nil {
		hundred := 100
		s.last.Pct = &hundred
		s.sendLocked("succeeded", nil)
		return
	}
	msg := err.Error()
	if errors.Is(err, context.Canceled) {
		msg = "canceled"
	}
	s.r.log.Info("job failed", "job_id", s.jobID)
	s.sendLocked("failed", &msg)
}

func (s *sender) sendLocked(state string, errText *string) {
	s.pending = false
	s.lastSent = time.Now()
	p := progress{JobID: s.jobID, Phase: s.last.Phase, Pct: s.last.Pct, State: state, Error: errText}
	if s.last.Message != "" {
		m := s.last.Message
		p.Message = &m
	}
	if s.r.cfg.Notifier != nil {
		s.r.cfg.Notifier.Notify(context.WithoutCancel(s.r.ctx), "job.progress", p, s.to)
	}
}
