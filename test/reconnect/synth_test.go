//go:build integration

package reconnect_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// The synthetic event source stands in for sessions (M4). Choice, recorded here because
// the spec has no M3 event producer: a test-only daemon module emits `session.event`
// notifications (SPEC 6.3) through the connection registry's rpc.Notifier with one
// gap-free seq 1, 2, 3, ... and answers the resume request on the schema's own method
// `session.events` with after_seq (SPEC 6.2). The method is in the generated permission
// table, so the router's role and session-scope checks (owner, session id resolved by
// the terminal module against a real sessions row) apply as they will to the real one;
// nothing bypasses authorization. M4's session module replaces the module, not the test.

const (
	synthSession  = "5d1f0c3e-8a7b-4c2d-9e6f-0a1b2c3d4e5f" // UUID v4 (common.json session_id)
	synthInterval = 10 * time.Millisecond                  // the source's own pace, not test synchronization
	pageLimit     = 50                                     // keeps a page inside one frame (a longer wait than a page is several pages)
)

type sessionEvent struct {
	SessionID string            `json:"session_id"`
	Seq       int64             `json:"seq"`
	TS        int64             `json:"ts"`
	Kind      string            `json:"kind"`
	Payload   map[string]string `json:"payload"`
}

type synth struct {
	mu       sync.Mutex
	log      []sessionEvent // log[i].Seq == i+1: the stored stream a resume reads
	notifier rpc.Notifier
	stop     chan struct{}
	done     chan struct{}
}

// Module registers session.events and keeps the notifier; Start begins emitting. The
// harness boots the daemon twice in relay mode, so Init resets the log and Stop of a
// source that never started does nothing.
func (s *synth) Module() daemon.Module {
	return daemon.Module{Name: "synthetic-events", Order: daemon.OrderTerminal + 1, Init: func(d *daemon.Deps) error {
		router, ok1 := daemon.Lookup[*rpc.Router](d)
		n, ok2 := daemon.Lookup[rpc.Notifier](d)
		if !ok1 || !ok2 {
			return errors.New("synthetic events: the core module does not provide the router and the notifier")
		}
		s.mu.Lock()
		s.log, s.notifier = nil, n
		s.mu.Unlock()
		router.Register("session.events", s.resume)
		d.OnStop(func() error { s.Stop(); return nil })
		return nil
	}}
}

// resume answers session.events with after_seq: every stored event above it, at most
// limit, and the highest seq stored.
func (s *synth) resume(_ context.Context, req *rpc.Request) (any, error) {
	var p struct {
		SessionID string `json:"session_id"`
		AfterSeq  *int64 `json:"after_seq"`
		Limit     int    `json:"limit"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.AfterSeq == nil || p.SessionID != synthSession {
		return nil, errors.New("synthetic events: only the after_seq form of the synthetic session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []sessionEvent{}
	for i := max(*p.AfterSeq, 0); i < int64(len(s.log)) && len(out) < p.Limit; i++ {
		out = append(out, s.log[i])
	}
	return map[string]any{"events": out, "last_seq": int64(len(s.log))}, nil
}

// Start emits one event every synthInterval until Stop. Storing and notifying happen under
// one lock, so a connection registered at any instant sees stored = delivered-before plus
// delivered-after with no event in neither.
func (s *synth) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		return
	}
	s.stop, s.done = make(chan struct{}), make(chan struct{})
	go func(stop <-chan struct{}, done chan<- struct{}) {
		defer close(done)
		tk := time.NewTicker(synthInterval)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				s.mu.Lock()
				ev := sessionEvent{SessionID: synthSession, Seq: int64(len(s.log)) + 1, TS: time.Now().UnixMilli(),
					Kind: "cwd_changed", Payload: map[string]string{"cwd": "/synthetic"}}
				s.log = append(s.log, ev)
				s.notifier.Notify(context.Background(), "session.event", ev, rpc.Audience{Kind: rpc.AudienceAdmins})
				s.mu.Unlock()
			}
		}
	}(s.stop, s.done)
}

// Stop ends the emitter and waits for it; it does nothing when none runs.
func (s *synth) Stop() {
	s.mu.Lock()
	stop, done := s.stop, s.done
	s.stop = nil
	s.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
}

// Head is the highest seq emitted.
func (s *synth) Head() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.log))
}

// feed is the app side of the stream: client.Seq dedupes by seq, session.events with
// after_seq = Seq.Last() resumes. Live notifications are queued in arrival order and
// applied only after the resume page, so the application order is the exact seq order
// (a live event that arrives before the page waits for it). The arrival order across the
// redial is the client's own: Notifications() is one in-order channel across redials.
type feed struct {
	mu       sync.Mutex
	seq      client.Seq
	accepted []int64 // seqs in the order the app applied them
	inbox    []int64 // live, not yet applied
	live     []liveEvent
	liveSeen map[int64]bool
	dupLive  []int64 // seqs that arrived live twice: the server sent an event twice
	afters   []int64 // after_seq of every resume request
	pageNew  int     // events only the resume page supplied (missed while down)
	sig      chan struct{}
}

type liveEvent struct {
	seq int64
	at  time.Time
}

func newFeed(c *client.Client) *feed {
	f := &feed{liveSeen: map[int64]bool{}, sig: make(chan struct{}, 1)}
	go func() {
		for n := range c.Notifications() {
			var ev struct {
				Seq int64 `json:"seq"`
			}
			if n.Method == "session.event" && json.Unmarshal(n.Params, &ev) == nil {
				f.arrive(ev.Seq)
			}
		}
	}()
	return f
}

func (f *feed) arrive(seq int64) {
	f.mu.Lock()
	if f.liveSeen[seq] {
		f.dupLive = append(f.dupLive, seq)
	}
	f.liveSeen[seq] = true
	f.inbox = append(f.inbox, seq)
	f.live = append(f.live, liveEvent{seq, time.Now()})
	if seq == f.seq.Last()+1 { // the next event of an unbroken stream is applied at once; one ahead of a gap waits for the page
		f.apply(seq)
	}
	f.mu.Unlock()
	select {
	case f.sig <- struct{}{}:
	default:
	}
}

// apply records seq for the app; the lock is held. False means a duplicate.
func (f *feed) apply(seq int64) bool {
	if !f.seq.Add(seq) {
		return false
	}
	f.accepted = append(f.accepted, seq)
	return true
}

// applyLive applies the queued live events in arrival order; seqs the page supplied are
// duplicates and drop out.
func (f *feed) applyLive() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.inbox {
		f.apply(s)
	}
	f.inbox = nil
}

// resume asks for everything after the last contiguous seq, page by page, and applies
// it. It returns the highest seq the pages covered, which equals the server's head at the
// time of the last request.
func (f *feed) resume(t *testing.T, c *client.Client) int64 {
	t.Helper()
	for {
		f.mu.Lock()
		after := f.seq.Last()
		f.afters = append(f.afters, after)
		f.mu.Unlock()
		var res struct {
			Events []struct {
				Seq int64 `json:"seq"`
			} `json:"events"`
			LastSeq int64 `json:"last_seq"`
		}
		decode(t, "session.events", call(t, c, "session.events",
			map[string]any{"session_id": synthSession, "after_seq": after, "limit": pageLimit}), &res)
		f.mu.Lock()
		for i, e := range res.Events {
			if e.Seq != after+1+int64(i) {
				f.mu.Unlock()
				t.Fatalf("session.events after_seq %d: event %d has seq %d, want %d (a page must be contiguous from after_seq)",
					after, i, e.Seq, after+1+int64(i))
			}
			if f.apply(e.Seq) {
				f.pageNew++
			}
		}
		f.mu.Unlock()
		last := after + int64(len(res.Events))
		if len(res.Events) < pageLimit {
			if last != res.LastSeq {
				t.Fatalf("session.events after_seq %d returned %d events but last_seq %d: events missing from the page", after, len(res.Events), res.LastSeq)
			}
			return last
		}
	}
}

// waitLiveBeyond waits until a live event with seq above after arrived at or later than
// since, and returns when it arrived: the stream is flowing again. It waits on the
// arrival signal with a deadline.
func (f *feed) waitLiveBeyond(t *testing.T, after int64, since time.Time) time.Time {
	t.Helper()
	deadline := time.NewTimer(harness.Wait)
	defer deadline.Stop()
	for {
		f.mu.Lock()
		for _, e := range f.live {
			if e.seq > after && !e.at.Before(since) {
				f.mu.Unlock()
				return e.at
			}
		}
		f.mu.Unlock()
		select {
		case <-f.sig:
		case <-deadline.C:
			t.Fatalf("no live event above seq %d within %v after the resume: the stream did not continue", after, harness.Wait)
		}
	}
}

// checkStream is the exact assertion: the applied seqs are 1..head in order, each once;
// no event arrived live twice; every resume asked from a seq no lower than the one
// before.
func (f *feed) checkStream(t testing.TB, head int64) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := contiguousFrom1(f.accepted); err != nil {
		t.Errorf("applied event seqs: %v", err)
	}
	if int64(len(f.accepted)) != head || f.seq.Last() != head {
		t.Errorf("applied %d events, last contiguous seq %d, server emitted %d: events missing", len(f.accepted), f.seq.Last(), head)
	}
	if len(f.dupLive) != 0 {
		t.Errorf("%d events arrived live twice (first: seq %d): duplicated events on the wire", len(f.dupLive), f.dupLive[0])
	}
	if !slices.IsSorted(f.afters) {
		t.Errorf("resume after_seq values %v are not non-decreasing", f.afters)
	}
}

// contiguousFrom1 reports a duplicate, a gap or a wrong order in a seq list that must be
// 1, 2, 3, ...
func contiguousFrom1(seqs []int64) error {
	for i, s := range seqs {
		if s != int64(i)+1 {
			return fmt.Errorf("position %d holds seq %d, want %d", i, s, i+1)
		}
	}
	return nil
}
