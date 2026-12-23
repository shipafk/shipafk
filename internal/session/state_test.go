package session_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/store"
)

const (
	stateTestMember  = "01J00000000000000000000001"
	stateTestProject = "01J00000000000000000000002"
)

var stateTestStart = time.UnixMilli(1765000000000)

var stateTestStates = []session.State{
	session.StateStarting, session.StateWorking, session.StateAwaitingApproval,
	session.StateAwaitingInput, session.StateParked, session.StateEnded, session.StateFailed,
}

// stateTestLegal is every legal move, written out here so that the test does not take the
// answer from the code it checks.
var stateTestLegal = map[[2]session.State]bool{
	{session.StateStarting, session.StateWorking}:       true,
	{session.StateStarting, session.StateAwaitingInput}: true,
	{session.StateStarting, session.StateParked}:        true,
	{session.StateStarting, session.StateFailed}:        true,
	{session.StateStarting, session.StateEnded}:         true,

	{session.StateWorking, session.StateAwaitingApproval}: true,
	{session.StateWorking, session.StateAwaitingInput}:    true,
	{session.StateWorking, session.StateParked}:           true,
	{session.StateWorking, session.StateEnded}:            true,
	{session.StateWorking, session.StateFailed}:           true,

	{session.StateAwaitingApproval, session.StateWorking}:       true,
	{session.StateAwaitingApproval, session.StateAwaitingInput}: true,
	{session.StateAwaitingApproval, session.StateParked}:        true,
	{session.StateAwaitingApproval, session.StateEnded}:         true,
	{session.StateAwaitingApproval, session.StateFailed}:        true,

	{session.StateAwaitingInput, session.StateWorking}: true,
	{session.StateAwaitingInput, session.StateParked}:  true,
	{session.StateAwaitingInput, session.StateEnded}:   true,
	{session.StateAwaitingInput, session.StateFailed}:  true,

	{session.StateParked, session.StateWorking}:          true,
	{session.StateParked, session.StateAwaitingInput}:    true,
	{session.StateParked, session.StateAwaitingApproval}: true,
	{session.StateParked, session.StateEnded}:            true,
	{session.StateParked, session.StateFailed}:           true,

	{session.StateEnded, session.StateStarting}:  true,
	{session.StateFailed, session.StateStarting}: true,
}

type stateTestSent struct {
	event  string
	params map[string]any
	to     rpc.Audience
}

type stateTestNotifier struct {
	mu   sync.Mutex
	sent []stateTestSent
}

func (n *stateTestNotifier) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	n.mu.Lock()
	defer n.mu.Unlock()
	p, _ := params.(map[string]any)
	n.sent = append(n.sent, stateTestSent{event: event, params: p, to: to})
}

func (n *stateTestNotifier) all() []stateTestSent {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.sent)
}

type stateTestEnv struct {
	t        *testing.T
	db       *sql.DB
	svc      *session.Service
	notifier *stateTestNotifier
	logs     *bytes.Buffer
	next     int
}

func newStateTestEnv(t *testing.T, mods ...func(*session.Config)) *stateTestEnv {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	e := &stateTestEnv{t: t, db: db, notifier: &stateTestNotifier{}, logs: &bytes.Buffer{}}
	e.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?,?,?,?)`,
		stateTestMember, "Alice", "owner", stateTestStart.UnixMilli())
	e.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,?,?,?,?,?)`,
		stateTestProject, "proj", "proj", "/work/proj", "main", stateTestStart.UnixMilli())
	cfg := session.Config{
		DB:       db,
		Notifier: e.notifier,
		Clock:    clock.NewFake(stateTestStart.Add(time.Minute)),
		Logger:   slog.New(slog.NewTextHandler(e.logs, nil)),
		Memory:   func() (uint64, error) { return 8 << 30, nil },
	}
	for _, m := range mods {
		m(&cfg)
	}
	e.svc, err = session.New(cfg)
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	t.Cleanup(func() { e.svc.Close() })
	return e
}

func (e *stateTestEnv) exec(query string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(query, args...); err != nil {
		e.t.Fatalf("exec: %v", err)
	}
}

// insert adds a session in a state and returns its id.
func (e *stateTestEnv) insert(state session.State) string {
	e.t.Helper()
	e.next++
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", e.next)
	var endedAt, endReason any
	if state == session.StateEnded || state == session.StateFailed {
		endedAt, endReason = stateTestStart.UnixMilli(), "earlier"
	}
	e.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated,
		created_at, updated_at, ended_at, end_reason) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, stateTestProject, stateTestMember, "stub", id, string(state), "/work/tree", 1,
		stateTestStart.UnixMilli(), stateTestStart.UnixMilli(), endedAt, endReason)
	return id
}

func (e *stateTestEnv) row(id string) (state session.State, endedAt sql.NullInt64, endReason sql.NullString) {
	e.t.Helper()
	if err := e.db.QueryRow(`SELECT state, ended_at, end_reason FROM sessions WHERE id = ?`, id).
		Scan(&state, &endedAt, &endReason); err != nil {
		e.t.Fatalf("read the session: %v", err)
	}
	return state, endedAt, endReason
}

func stateTestRefusal(t *testing.T, err error, code string) string {
	t.Helper()
	var re *rpc.Error
	if !errors.As(err, &re) || re.DataCode != code {
		t.Fatalf("error %v, want %s", err, code)
	}
	return re.Message
}

func TestF13_stateTableEveryPair(t *testing.T) {
	pairs := 0
	for _, from := range stateTestStates {
		for _, to := range stateTestStates {
			pairs++
			t.Run(string(from)+" to "+string(to), func(t *testing.T) {
				e := newStateTestEnv(t)
				id := e.insert(from)
				var calls []session.State
				e.svc.OnState(func(_ context.Context, was session.State, now session.Session) {
					if now.ID != id || now.State != to {
						t.Errorf("OnState got session %s in %s, want %s in %s", now.ID, now.State, id, to)
					}
					calls = append(calls, was)
				})

				err := e.svc.SetState(context.Background(), id, to, "why")

				state, _, _ := e.row(id)
				sent := e.notifier.all()
				if from == to || !stateTestLegal[[2]session.State{from, to}] {
					if from == to && err != nil {
						t.Fatalf("the same state: %v, want no error", err)
					}
					if from != to {
						stateTestRefusal(t, err, "failed_precondition")
						for _, want := range []string{"from=" + string(from), "to=" + string(to)} {
							if !strings.Contains(e.logs.String(), want) {
								t.Errorf("the log lacks %q: %s", want, e.logs.String())
							}
						}
					}
					if state != from || len(sent) != 0 || len(calls) != 0 {
						t.Errorf("state %s, %d events, %d callbacks; want %s and none", state, len(sent), len(calls), from)
					}
					return
				}
				if err != nil {
					t.Fatalf("SetState: %v", err)
				}
				if state != to {
					t.Errorf("stored state %s, want %s", state, to)
				}
				if !slices.Equal(calls, []session.State{from}) {
					t.Errorf("OnState ran with %v, want once with %s", calls, from)
				}
				if len(sent) != 1 {
					t.Fatalf("%d events, want 1", len(sent))
				}
				got := sent[0]
				if got.event != "session.updated" || got.params["session_id"] != id || got.params["state"] != string(to) ||
					got.params["updated_at"] != stateTestStart.Add(time.Minute).UnixMilli() {
					t.Errorf("sent %s %v", got.event, got.params)
				}
				if got.to != (rpc.Audience{Kind: rpc.AudienceProject, ProjectID: stateTestProject}) {
					t.Errorf("sent to %+v, want the project", got.to)
				}
			})
		}
	}
	if pairs != 49 {
		t.Fatalf("checked %d pairs, want 49", pairs)
	}
}

func TestF13_endIsRecordedAndResumeClearsIt(t *testing.T) {
	e := newStateTestEnv(t)
	id := e.insert(session.StateWorking)
	if err := e.svc.SetState(context.Background(), id, session.StateFailed, "exit 9"); err != nil {
		t.Fatalf("SetState failed: %v", err)
	}
	_, endedAt, reason := e.row(id)
	if endedAt.Int64 != stateTestStart.Add(time.Minute).UnixMilli() || reason.String != "exit 9" {
		t.Errorf("ended_at %v, end_reason %v after the end", endedAt, reason)
	}
	if err := e.svc.SetState(context.Background(), id, session.StateStarting, ""); err != nil {
		t.Fatalf("SetState starting: %v", err)
	}
	if _, endedAt, reason := e.row(id); endedAt.Valid || reason.Valid {
		t.Errorf("ended_at %v, end_reason %v after the resume, want NULL", endedAt, reason)
	}
}

func TestF13_concurrentMovesGiveOneLegalHistory(t *testing.T) {
	for _, targets := range [][2]session.State{
		{session.StateAwaitingApproval, session.StateEnded},
		{session.StateAwaitingInput, session.StateAwaitingApproval},
		{session.StateEnded, session.StateFailed},
		{session.StateParked, session.StateParked},
	} {
		t.Run(string(targets[0])+" and "+string(targets[1]), func(t *testing.T) {
			for range 20 {
				e := newStateTestEnv(t)
				id := e.insert(session.StateWorking)
				start := make(chan struct{})
				var errs [2]error
				var wg sync.WaitGroup
				for i, to := range targets {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						errs[i] = e.svc.SetState(context.Background(), id, to, "")
					}()
				}
				close(start)
				wg.Wait()

				for _, err := range errs {
					if err != nil {
						stateTestRefusal(t, err, "failed_precondition")
					}
				}
				at := session.StateWorking
				sent := e.notifier.all()
				for _, s := range sent {
					next := session.State(fmt.Sprint(s.params["state"]))
					if !stateTestLegal[[2]session.State{at, next}] {
						t.Fatalf("the history moves from %s to %s", at, next)
					}
					at = next
				}
				if state, _, _ := e.row(id); state != at || len(sent) == 0 {
					t.Fatalf("stored state %s after %d events that end in %s", state, len(sent), at)
				}
				if targets[0] == targets[1] && len(sent) != 1 {
					t.Fatalf("%d events for one move asked twice, want 1", len(sent))
				}
			}
		})
	}
}

func TestF13_5_sessionLimit(t *testing.T) {
	e := newStateTestEnv(t)
	// Sessions that do not run are not counted.
	for _, s := range []session.State{session.StateParked, session.StateEnded, session.StateFailed} {
		e.insert(s)
	}
	running := []session.State{session.StateStarting, session.StateWorking, session.StateAwaitingApproval, session.StateAwaitingInput}
	for i := range 19 {
		e.insert(running[i%len(running)])
	}
	if err := e.svc.CanStart(context.Background()); err != nil {
		t.Fatalf("the 20th session: %v", err)
	}
	e.insert(session.StateStarting)
	msg := stateTestRefusal(t, e.svc.CanStart(context.Background()), "resource_exhausted")
	if !strings.Contains(msg, "20 of 20") || !strings.Contains(msg, "8192 MiB") {
		t.Errorf("the message lacks the counts: %q", msg)
	}
}

func TestF13_5_configuredSessionLimit(t *testing.T) {
	e := newStateTestEnv(t, func(c *session.Config) { c.Limits.MaxSessions = 1 })
	e.insert(session.StateWorking)
	msg := stateTestRefusal(t, e.svc.CanStart(context.Background()), "resource_exhausted")
	if !strings.Contains(msg, "1 of 1") {
		t.Errorf("the message lacks the counts: %q", msg)
	}
}

func TestF13_5_memoryFloor(t *testing.T) {
	free := uint64(900 << 20)
	e := newStateTestEnv(t, func(c *session.Config) {
		c.Memory = func() (uint64, error) { return free, nil }
	})
	msg := stateTestRefusal(t, e.svc.CanStart(context.Background()), "resource_exhausted")
	for _, want := range []string{"0 of 20", "900 MiB", "1024 MiB"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the message lacks %q: %q", want, msg)
		}
	}
	free = 1 << 30
	if err := e.svc.CanStart(context.Background()); err != nil {
		t.Errorf("with 1 GiB free: %v", err)
	}
}

func TestF13_5_unreadableMemoryIsLoggedOnceAndRefusesNothing(t *testing.T) {
	e := newStateTestEnv(t, func(c *session.Config) {
		c.Memory = func() (uint64, error) { return 0, errors.New("no reading") }
	})
	for range 2 {
		if err := e.svc.CanStart(context.Background()); err != nil {
			t.Fatalf("CanStart: %v", err)
		}
	}
	if n := strings.Count(e.logs.String(), "available memory cannot be read"); n != 1 {
		t.Errorf("logged %d times, want once", n)
	}
}

func TestF13_5_systemMemoryCanBeRead(t *testing.T) {
	e := newStateTestEnv(t, func(c *session.Config) {
		c.Memory = nil
		c.Limits.MinFreeMemory = 1
	})
	if err := e.svc.CanStart(context.Background()); err != nil {
		t.Fatalf("CanStart: %v", err)
	}
	if strings.Contains(e.logs.String(), "available memory cannot be read") {
		t.Errorf("the system's memory was not read: %s", e.logs.String())
	}
}
