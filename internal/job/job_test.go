package job_test

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
)

// sent is one event the fake notifier received.
type sent struct {
	event  string
	params map[string]any
	to     rpc.Audience
}

type fakeNotifier struct {
	mu  sync.Mutex
	got []sent
}

func (f *fakeNotifier) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	b, err := json.Marshal(params)
	if err != nil {
		panic(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		panic(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, sent{event, m, to})
}

func (f *fakeNotifier) of(jobID string) []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sent
	for _, s := range f.got {
		if s.params["job_id"] == jobID {
			out = append(out, s)
		}
	}
	return out
}

// final waits until the job's last event is not running and returns all of its events.
func (f *fakeNotifier) final(t *testing.T, jobID string) []sent {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ev := f.of(jobID)
		if n := len(ev); n > 0 && ev[n-1].params["state"] != "running" {
			return ev
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("job %s sent no final event", jobID)
	return nil
}

type member struct{ id string }

func (m member) Pairing() bool                  { return false }
func (m member) Role() rpc.Role                 { return rpc.RoleAdmin }
func (m member) Revoked() bool                  { return false }
func (m member) MemberID() string               { return m.id }
func (m member) DeviceID() string               { return "dev-" + m.id }
func (m member) HasProjectAccess(_ string) bool { return true }

func newRegistry(t *testing.T, interval time.Duration) (*job.Registry, *fakeNotifier, context.CancelFunc) {
	t.Helper()
	n := &fakeNotifier{}
	ctx, cancel := context.WithCancel(context.Background())
	r := job.New(ctx, job.Config{Notifier: n, IDs: id.NewGenerator(time.Now), Interval: interval})
	t.Cleanup(func() { cancel(); r.Wait() })
	return r, n, cancel
}

func start(t *testing.T, r *job.Registry, memberID string, fn func(context.Context, func(job.Update)) error) string {
	t.Helper()
	jobID, err := r.Start(memberID, fn)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !id.Valid(jobID) {
		t.Fatalf("job id %q is not a ULID", jobID)
	}
	return jobID
}

func TestF32_registryIsBusyWhileAJobRuns(t *testing.T) {
	r, n, _ := newRegistry(t, time.Millisecond)
	if reason, busy := r.Busy(); busy || reason != "" {
		t.Fatalf("Busy = %q, %v before any job", reason, busy)
	}
	release := make(chan struct{})
	jobID := start(t, r, "01JALICE0000000000000000AA", func(context.Context, func(job.Update)) error {
		<-release
		return errors.New("failed")
	})
	if reason, busy := r.Busy(); !busy || reason == "" {
		t.Errorf("Busy = %q, %v while a job runs", reason, busy)
	}
	close(release)
	n.final(t, jobID)
	if reason, busy := r.Busy(); busy {
		t.Errorf("Busy = %q, %v after the job ended", reason, busy)
	}
}

// checkShape fails unless params are exactly the job.progress members of events.json.
func checkShape(t *testing.T, p map[string]any) {
	t.Helper()
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"error", "job_id", "message", "pct", "phase", "state"}; !slices.Equal(keys, want) {
		t.Fatalf("job.progress members = %v, want %v", keys, want)
	}
	if _, ok := p["phase"].(string); !ok {
		t.Fatalf("phase %v is not a string", p["phase"])
	}
	if pct, ok := p["pct"].(float64); p["pct"] != nil && (!ok || pct < 0 || pct > 100 || pct != float64(int(pct))) {
		t.Fatalf("pct %v is not null or an integer 0..100", p["pct"])
	}
	if !slices.Contains([]any{"running", "succeeded", "failed"}, p["state"]) {
		t.Fatalf("state %v is not in the events.json enum", p["state"])
	}
	for _, k := range []string{"message", "error"} {
		if _, ok := p[k].(string); p[k] != nil && !ok {
			t.Fatalf("%s %v is not null or a string", k, p[k])
		}
	}
}

func pct(n int) *int { return &n }

func TestF10_A1_jobProgressGoesToTheStartingMemberOnly(t *testing.T) {
	r, n, _ := newRegistry(t, time.Millisecond)
	alice, bob := member{"01JALICE0000000000000000AA"}, member{"01JBOB000000000000000000BB"}
	jobID := start(t, r, alice.id, func(ctx context.Context, report func(job.Update)) error {
		report(job.Update{Phase: "Receiving objects", Pct: pct(40), Message: "40 of 100"})
		time.Sleep(20 * time.Millisecond)
		return nil
	})
	ev := n.final(t, jobID)
	for _, e := range ev {
		if e.event != "job.progress" {
			t.Fatalf("event %q, want job.progress", e.event)
		}
		checkShape(t, e.params)
		if !e.to.Includes(alice) || e.to.Includes(bob) {
			t.Fatalf("audience %+v: want the starting member's devices only", e.to)
		}
	}
	last := ev[len(ev)-1].params
	if last["state"] != "succeeded" || last["error"] != nil {
		t.Fatalf("final event %v: want state succeeded and error null", last)
	}
	if !slices.ContainsFunc(ev, func(s sent) bool {
		p := s.params
		return p["state"] == "running" && p["phase"] == "Receiving objects" && p["pct"] == float64(40) && p["message"] == "40 of 100"
	}) {
		t.Fatalf("events %v: want the running report (phase, pct, message)", ev)
	}
}

func TestF10_A4_failedJobEndsFailedWithTheError(t *testing.T) {
	r, n, _ := newRegistry(t, time.Millisecond)
	jobID := start(t, r, "01JALICE0000000000000000AA", func(context.Context, func(job.Update)) error {
		return errors.New("network: could not resolve host")
	})
	ev := n.final(t, jobID)
	last := ev[len(ev)-1].params
	checkShape(t, last)
	if last["state"] != "failed" || last["error"] != "network: could not resolve host" {
		t.Fatalf("final event %v: want failed with the error text", last)
	}
	if got := len(ev) - len(slices.DeleteFunc(slices.Clone(ev), func(s sent) bool { return s.params["state"] != "running" })); got != 1 {
		t.Fatalf("%d final events, want exactly 1", got)
	}
}

// A fast operation reports thousands of times; the registry sends a bounded number of
// running events (rate-limited and coalesced) and always the final one.
func TestF10_A1_progressIsRateLimitedAndCoalesced(t *testing.T) {
	r, n, _ := newRegistry(t, time.Hour)
	jobID := start(t, r, "01JALICE0000000000000000AA", func(_ context.Context, report func(job.Update)) error {
		for i := range 10000 {
			report(job.Update{Phase: "Receiving objects", Pct: pct(i % 101)})
		}
		return nil
	})
	ev := n.final(t, jobID)
	running := 0
	for _, e := range ev {
		checkShape(t, e.params)
		if e.params["state"] == "running" {
			running++
		}
	}
	if running > 2 {
		t.Fatalf("%d running events for 10,000 reports within one interval, want at most 2", running)
	}
	if last := ev[len(ev)-1].params; last["state"] != "succeeded" {
		t.Fatalf("final event %v, want succeeded", last)
	}
}

func TestF10_A4_cancelEndsTheJobFailed(t *testing.T) {
	r, n, _ := newRegistry(t, time.Millisecond)
	started := make(chan struct{})
	jobID := start(t, r, "01JALICE0000000000000000AA", func(ctx context.Context, _ func(job.Update)) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	<-started
	if !r.Cancel(jobID) {
		t.Fatal("Cancel of a running job answered false")
	}
	ev := n.final(t, jobID)
	last := ev[len(ev)-1].params
	checkShape(t, last)
	if last["state"] != "failed" || last["error"] == nil {
		t.Fatalf("final event of a canceled job %v: want failed with an error", last)
	}
	if r.Cancel(jobID) {
		t.Fatal("Cancel of an ended job answered true")
	}
	if r.Cancel("01JNOSUCHJOB0000000000000Z") {
		t.Fatal("Cancel of an unknown job answered true")
	}
}

// Every job goroutine ends when the daemon's context ends, and no job starts afterwards.
func TestF10_A4_daemonStopEndsEveryJobWithoutLeak(t *testing.T) {
	before := runtime.NumGoroutine()
	n := &fakeNotifier{}
	ctx, cancel := context.WithCancel(context.Background())
	r := job.New(ctx, job.Config{Notifier: n, IDs: id.NewGenerator(time.Now), Interval: time.Millisecond})
	var wg sync.WaitGroup
	wg.Add(20)
	for range 20 {
		start(t, r, "01JALICE0000000000000000AA", func(ctx context.Context, report func(job.Update)) error {
			wg.Done()
			report(job.Update{Phase: "waiting"})
			<-ctx.Done()
			return ctx.Err()
		})
	}
	wg.Wait()
	cancel()
	done := make(chan struct{})
	go func() { r.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the daemon context ended")
	}
	if _, err := r.Start("01JALICE0000000000000000AA", func(context.Context, func(job.Update)) error { return nil }); err == nil {
		t.Fatal("Start after the daemon stopped succeeded")
	}
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > before {
		t.Fatalf("%d goroutines after the daemon stopped, %d before: a job goroutine leaked", got, before)
	}
}
