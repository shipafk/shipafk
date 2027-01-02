package hosted_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/test/harness"
)

const (
	wait = 10 * time.Second
	// atFifteen is the look at which a server that was idle from the start stops after 15
	// minutes: the idle time begins at the first look.
	atFifteen = int(15*time.Minute/hosted.IdleLook) + 1
)

var start = time.Unix(1765000000, 0)

// looked advances clk by one look and returns once the loop has armed its timer again, or
// once ended says that the loop has asked for the exit.
func looked(t *testing.T, clk *clock.Fake, ended func() bool) (exited bool) {
	t.Helper()
	clk.Advance(hosted.IdleLook)
	for deadline := time.Now().Add(wait); ; time.Sleep(time.Millisecond) {
		if ended() {
			return true
		}
		if clk.Pending() == 1 {
			return false
		}
		if time.Now().After(deadline) {
			t.Fatal("the look did not end")
		}
	}
}

// idleRig is an Idle whose surroundings are recorded.
type idleRig struct {
	t    *testing.T
	clk  *clock.Fake
	log  bytes.Buffer // written by the loop only; read between looks
	stop func()

	mu      sync.Mutex
	reason  string // "" is idle
	blocked bool
	refused int
	events  []string
	parkErr error

	onLook func() // runs inside a look, without mu
	onPark func()

	exit chan int
	code int
}

func newIdleRig(t *testing.T, mods ...func(*hosted.Idle)) *idleRig {
	t.Helper()
	r := &idleRig{t: t, clk: clock.NewFake(start), exit: make(chan int, 1)}
	add := func(e string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.events = append(r.events, e)
	}
	i := hosted.Idle{
		Clock: r.clk, After: 15 * time.Minute, Log: slog.New(slog.NewTextHandler(&r.log, nil)),
		Checks: func() []hosted.Check {
			return []hosted.Check{func() (string, bool) {
				if r.onLook != nil {
					r.onLook()
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.reason, r.reason != ""
			}}
		},
		Block: func() {
			add("block")
			r.mu.Lock()
			defer r.mu.Unlock()
			r.blocked, r.refused = true, 0
		},
		Unblock: func() {
			add("unblock")
			r.mu.Lock()
			defer r.mu.Unlock()
			r.blocked = false
		},
		Refused: func() int {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.refused
		},
		Park: func(context.Context) error {
			add("park")
			if r.onPark != nil {
				r.onPark()
			}
			return r.parkErr
		},
		Resume: func() { add("resume") },
		Exit: func(code int) {
			add("exit")
			r.exit <- code
		},
	}
	for _, mod := range mods {
		mod(&i)
	}
	r.stop = i.Start()
	t.Cleanup(r.stop)
	return r
}

func (r *idleRig) set(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reason = reason
}

func (r *idleRig) isBlocked() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.blocked
}

func (r *idleRig) refuse() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refused++
}

func (r *idleRig) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// stays advances n looks and fails when one of them exits.
func (r *idleRig) stays(n int) {
	r.t.Helper()
	for i := range n {
		if looked(r.t, r.clk, func() bool { return len(r.exit) > 0 }) {
			r.t.Fatalf("exit at look %d of %d", i+1, n)
		}
	}
}

// exits advances n looks and wants the exit at the last one.
func (r *idleRig) exits(n int) {
	r.t.Helper()
	r.stays(n - 1)
	if !looked(r.t, r.clk, func() bool { return len(r.exit) > 0 }) {
		r.t.Fatalf("no exit at look %d; events %v", n, r.recorded())
	}
	r.code = <-r.exit
}

func TestF32_2_idleServerParksAndExits(t *testing.T) {
	r := newIdleRig(t)
	r.exits(atFifteen)
	if r.code != hosted.ExitIdle {
		t.Errorf("exit code %d, want %d", r.code, hosted.ExitIdle)
	}
	if got, want := r.recorded(), []string{"block", "park", "exit"}; !slices.Equal(got, want) {
		t.Errorf("events %v, want %v", got, want)
	}
	if !r.isBlocked() {
		t.Error("connections were accepted again before the exit")
	}
}

func TestF32_4_theIdleTimeStartsWhenTheServerBecomesIdle(t *testing.T) {
	r := newIdleRig(t)
	r.set("a session is working")
	r.stays(80)
	r.set("")
	r.stays(10)
	r.set("a session is working")
	r.stays(1)
	r.set("")
	r.exits(atFifteen)
}

func TestF32_aReasonInTheLastLookStopsTheStop(t *testing.T) {
	r := newIdleRig(t)
	r.onLook = func() {
		if r.isBlocked() {
			r.set("a device is connected")
		}
	}
	r.stays(atFifteen)
	if got, want := r.recorded(), []string{"block", "unblock"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	r.onLook = nil
	r.set("")
	r.exits(atFifteen)
}

func TestF32_aDeviceRefusedDuringTheLastLookStopsTheStop(t *testing.T) {
	r := newIdleRig(t)
	r.onLook = func() {
		if r.isBlocked() {
			r.refuse()
		}
	}
	r.stays(atFifteen)
	if got, want := r.recorded(), []string{"block", "unblock"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	r.onLook = nil
	r.exits(atFifteen)
}

func TestF32_aDeviceRefusedWhileParkingResumesTheSessions(t *testing.T) {
	r := newIdleRig(t)
	r.onPark = r.refuse
	r.stays(atFifteen)
	if got, want := r.recorded(), []string{"block", "park", "unblock", "resume"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	r.onPark = nil
	r.exits(atFifteen)
}

func TestF32_aFailedParkingDoesNotExit(t *testing.T) {
	r := newIdleRig(t)
	r.parkErr = errors.New("park")
	r.stays(atFifteen)
	// The parking resumes the sessions itself.
	if got, want := r.recorded(), []string{"block", "park", "unblock"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	r.parkErr = nil
	r.exits(atFifteen)
}

// A machine that freezes the server is told that it is needed, and nothing is stopped.
func TestF32_aServerThatIsFrozenIsNotStopped(t *testing.T) {
	var awake atomic.Int64
	r := newIdleRig(t, func(i *hosted.Idle) { i.Awake = func() error { awake.Add(1); return nil } })
	count := func(looks int) int {
		before := awake.Load()
		r.stays(looks)
		return int(awake.Load() - before)
	}
	r.set("a session is working")
	if n := count(80); n != 80 {
		t.Errorf("told %d times in 80 busy looks", n)
	}
	r.set("")
	if n := count(atFifteen - 1); n != atFifteen-1 {
		t.Errorf("told %d times in the %d looks of the idle time", n, atFifteen-1)
	}
	if n := count(50); n != 0 {
		t.Errorf("told %d times after the idle time", n)
	}
	r.set("a device is connected")
	if n := count(3); n != 3 {
		t.Errorf("told %d times in 3 busy looks after a freeze", n)
	}
	if got := r.recorded(); len(got) != 0 {
		t.Errorf("events %v, want none", got)
	}
}

func TestF32_aMachineThatCannotBeToldIsLogged(t *testing.T) {
	r := newIdleRig(t, func(i *hosted.Idle) { i.Awake = func() error { return errors.New("/run/secret-path") } })
	r.stays(2)
	if !strings.Contains(r.log.String(), "was not told") || strings.Contains(r.log.String(), "secret-path") {
		t.Errorf("log %q", r.log.String())
	}
}

func TestF32_aCheckThatCannotAskIsBusy(t *testing.T) {
	for name, mod := range map[string]func(*hosted.Idle){
		"no checks":   func(i *hosted.Idle) { i.Checks = nil },
		"a nil check": func(i *hosted.Idle) { i.Checks = func() []hosted.Check { return []hosted.Check{nil} } },
	} {
		t.Run(name, func(t *testing.T) {
			newIdleRig(t, mod).stays(2 * atFifteen)
		})
	}
}

func TestF32_theReasonIsLoggedOnceWhenItChanges(t *testing.T) {
	r := newIdleRig(t)
	r.set("a job is running")
	r.stays(5)
	r.set("an upload is running")
	r.stays(5)
	for _, reason := range []string{"a job is running", "an upload is running"} {
		if n := strings.Count(r.log.String(), reason); n != 1 {
			t.Errorf("%q was logged %d times", reason, n)
		}
	}
}

func TestF32_anIdleTimeOfZeroNeverStops(t *testing.T) {
	r := newIdleRig(t, func(i *hosted.Idle) { i.After = 0 })
	if n := r.clk.Pending(); n != 0 {
		t.Errorf("%d timers armed", n)
	}
}

func TestF32_stopEndsTheLoop(t *testing.T) {
	r := newIdleRig(t)
	r.stop()
	if n := r.clk.Pending(); n != 0 {
		t.Errorf("%d timers armed after stop", n)
	}
}

func TestF32_deviceAndUploadChecks(t *testing.T) {
	connections := 0
	device := daemon.DeviceCheck(func() int { return connections })
	var receiving atomic.Int64
	upload := daemon.UploadCheck(&receiving)
	for name, check := range map[string]hosted.Check{"device": device, "upload": upload} {
		if reason, busy := check(); busy || reason != "" {
			t.Errorf("%s: %q, %v with nothing there", name, reason, busy)
		}
	}
	connections = 1
	receiving.Add(1)
	for name, check := range map[string]hosted.Check{"device": device, "upload": upload} {
		if reason, busy := check(); !busy || reason == "" {
			t.Errorf("%s: %q, %v; want busy", name, reason, busy)
		}
	}
}

// server is a daemon of the idle module on a real database and real sessions.
type server struct {
	t      *testing.T
	clk    *clock.Fake
	dbPath string
	db     *sql.DB // closed when Run returns
	deps   *daemon.Deps
	done   chan struct{}
	err    error // of Run; read after done
}

const (
	memberID  = "01JMEMBER0000000000000000A"
	projectID = "01JCCCCCCCCCCCCCCCCCCCCCCC"
	sessionID = "00000000-0000-4000-8000-000000000001"
)

// startServer runs the idle module and extra with config as config.json. Its database holds
// one session that waits for input.
func startServer(t *testing.T, config string, extra ...daemon.Module) *server {
	t.Helper()
	dir := t.TempDir()
	layout := platform.Layout{
		Data: dir, DB: filepath.Join(dir, "test.db"), Run: filepath.Join(dir, "run"),
		Logs: filepath.Join(dir, "logs"), Log: filepath.Join(dir, "logs", "test.log"),
		Config: filepath.Join(dir, "config.json"),
	}
	if err := os.WriteFile(layout.Config, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &server{t: t, clk: clock.NewFake(start), dbPath: layout.DB, done: make(chan struct{})}
	ready := make(chan struct{})

	core := daemon.Module{Name: "core", Order: daemon.OrderCore, Init: func(d *daemon.Deps) error {
		db, err := store.Open(layout.DB)
		if err != nil {
			return err
		}
		d.OnStop(db.Close)
		s.db, s.deps = db, d
		for _, q := range []string{
			`INSERT INTO members (id, display_name, role, created_at) VALUES ('` + memberID + `', 'Asha', 'owner', 1)`,
			`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES ('` + projectID + `', 'p', 'P', '/p', 'main', 1)`,
			`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
				VALUES ('` + sessionID + `', '` + projectID + `', '` + memberID + `', 'stub-agent', 's', 'awaiting_input', '/p', 1, 1, 1)`,
		} {
			if _, err := db.Exec(q); err != nil {
				return err
			}
		}
		features := feature.New([]string{
			string(feature.Sessions), string(feature.Actions), string(feature.Landing), string(feature.Git),
		}, d.Log)
		router := rpc.NewRouter(d.Log)
		router.SetResolver("project_id", func(_ context.Context, id string) (rpc.Target, error) {
			return rpc.Target{ProjectID: id}, nil
		})
		reg := conn.NewRegistry(d.Log)
		return errors.Join(daemon.Provide(d, db), daemon.Provide(d, features), daemon.Provide(d, reg),
			daemon.Provide(d, router), daemon.Provide[rpc.Notifier](d, reg))
	}}
	sessions := daemon.Module{Name: "session", Order: daemon.OrderSession, Init: func(d *daemon.Deps) error {
		db, _ := daemon.Lookup[*sql.DB](d)
		reg, _ := daemon.Lookup[*conn.Registry](d)
		features, _ := daemon.Lookup[*feature.Set](d)
		terminals, err := terminal.New(terminal.Config{DB: db, Spawner: terminal.NewFakeSpawner()})
		if err != nil {
			return err
		}
		d.OnStop(func() error { return terminals.Shutdown(context.Background()) })
		svc, err := session.New(session.Config{DB: db, Notifier: reg, Features: features, Terminals: terminals})
		if err != nil {
			return err
		}
		d.OnStop(svc.Close)
		return daemon.Provide(d, svc)
	}}
	last := daemon.Module{Name: "last", Order: daemon.OrderDirect, Init: func(*daemon.Deps) error {
		close(ready)
		return nil
	}}

	ctx, cancel := context.WithCancel(context.Background())
	opts := daemon.Options{Layout: layout, Geteuid: func() int { return 1000 }}
	go func() {
		defer close(s.done)
		s.err = daemon.Run(ctx, opts, append([]daemon.Module{core, sessions, daemon.IdleModule(s.clk), last}, extra...))
	}()
	t.Cleanup(func() {
		cancel()
		<-s.done
	})
	select {
	case <-ready:
	case <-s.done:
		t.Fatalf("Run = %v", s.err)
	case <-time.After(wait):
		t.Fatal("the daemon did not start")
	}
	return s
}

func (s *server) exec(query string, args ...any) {
	s.t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		s.t.Fatal(err)
	}
}

func (s *server) ended() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *server) stays(n int) {
	s.t.Helper()
	for i := range n {
		if looked(s.t, s.clk, s.ended) {
			s.t.Fatalf("exit at look %d of %d", i+1, n)
		}
	}
}

// exits advances n looks and wants Run to end with ExitIdle at the last one.
func (s *server) exits(n int) {
	s.t.Helper()
	s.stays(n - 1)
	// The daemon takes a while to stop: the timer is not armed again, so this waits.
	s.clk.Advance(hosted.IdleLook)
	select {
	case <-s.done:
	case <-time.After(wait):
		s.t.Fatalf("no exit at look %d", n)
	}
	var exit *daemon.ExitError
	if !errors.As(s.err, &exit) || exit.Code != hosted.ExitIdle {
		s.t.Fatalf("Run = %v, want exit code %d", s.err, hosted.ExitIdle)
	}
}

func (s *server) sessionState() string {
	s.t.Helper()
	db, err := store.Open(s.dbPath)
	if err != nil {
		s.t.Fatal(err)
	}
	defer db.Close()
	var state string
	if err := db.QueryRow(`SELECT state FROM sessions WHERE id = ?`, sessionID).Scan(&state); err != nil {
		s.t.Fatal(err)
	}
	return state
}

const hostedConfig = `{"hosted":true}`

func TestF32_2_hostedDaemonParksItsSessionsAndExits(t *testing.T) {
	s := startServer(t, hostedConfig)
	s.exits(atFifteen)
	if st := s.sessionState(); st != "parked" {
		t.Errorf("session %s, want parked", st)
	}
}

func TestF32_4_aWorkingSessionWithoutADeviceKeepsTheDaemonUp(t *testing.T) {
	s := startServer(t, hostedConfig)
	s.exec(`UPDATE sessions SET state = 'working'`)
	s.stays(80)
	s.exec(`UPDATE sessions SET state = 'awaiting_input'`)
	s.exits(atFifteen)
}

const (
	insertApproval = `INSERT INTO approvals (id, session_id, seq, tool_name, tool_input, state, created_at)
		VALUES ('a', '` + sessionID + `', 1, 'Bash', '{}', ?, ?)`
	insertLanding = `INSERT INTO landings (id, project_id, session_id, mode, state, created_at, updated_at)
		VALUES (?, '` + projectID + `', '` + sessionID + `', 'queue', ?, 1, 1)`
)

func TestF32_eachStoredReasonAloneKeepsTheDaemonUp(t *testing.T) {
	for name, set := range map[string]func(*server){
		"starting": func(s *server) { s.exec(`UPDATE sessions SET state = 'starting'`) },
		"working":  func(s *server) { s.exec(`UPDATE sessions SET state = 'working'`) },
		"task": func(s *server) {
			s.exec(`INSERT INTO action_runs (id, project_id, action_id, member_id, workdir, state, started_at)
				VALUES ('r', ?, 'test', ?, '/p', 'running', 1)`, projectID, memberID)
		},
		"tasks cannot be read": func(s *server) { s.exec(`DROP TABLE action_runs`) },
		"queued landing":       func(s *server) { s.exec(insertLanding, "l", "queued") },
		"rebasing landing":     func(s *server) { s.exec(insertLanding, "l", "rebasing") },
		"resolving landing":    func(s *server) { s.exec(insertLanding, "l", "resolving") },
		"checking landing":     func(s *server) { s.exec(insertLanding, "l", "checking") },
		"pushing landing":      func(s *server) { s.exec(insertLanding, "l", "pushing") },
	} {
		t.Run(name, func(t *testing.T) {
			s := startServer(t, hostedConfig)
			set(s)
			s.stays(2 * atFifteen)
		})
	}
}

func TestF32_aLandingThatWaitsForAPersonDoesNotKeepTheDaemonUp(t *testing.T) {
	for _, states := range [][]string{
		{"conflict"}, {"awaiting_review"}, {"checks_failed"}, {"pr_open"}, {"needs_attention"}, {"landed"},
		{"cancelled"}, {"conflict", "queued"}, {"awaiting_review", "queued"},
	} {
		t.Run(strings.Join(states, " then "), func(t *testing.T) {
			s := startServer(t, hostedConfig)
			for i, st := range states {
				s.exec(insertLanding, "l"+string(rune('a'+i)), st)
			}
			s.exits(atFifteen)
		})
	}
}

func TestF32_aYoungApprovalKeepsTheDaemonUp(t *testing.T) {
	// deferred: the question was left to the agent's terminal.
	for _, state := range []string{"pending", "deferred"} {
		t.Run(state, func(t *testing.T) {
			s := startServer(t, hostedConfig)
			s.exec(`UPDATE sessions SET state = 'awaiting_approval'`)
			s.exec(insertApproval, state, start.UnixMilli())
			// It is 15 minutes old at look 30, where the idle time begins.
			s.exits(30 + atFifteen - 1)
			if st := s.sessionState(); st != "parked" {
				t.Errorf("session %s, want parked", st)
			}
		})
	}
}

func TestF32_anOldApprovalDoesNotKeepTheDaemonUp(t *testing.T) {
	s := startServer(t, hostedConfig)
	s.exec(`UPDATE sessions SET state = 'awaiting_approval'`)
	s.exec(insertApproval, "pending", start.Add(-time.Hour).UnixMilli())
	s.exits(atFifteen)
}

// The row of a service alone is no reason: only a marked service that is supervised is one.
func TestF32_aRunningServiceAloneDoesNotKeepTheDaemonUp(t *testing.T) {
	s := startServer(t, hostedConfig)
	s.exec(`INSERT INTO services (id, project_id, action_id, workdir, state) VALUES ('v', ?, 'dev', '/p', 'running')`, projectID)
	s.exits(atFifteen)
}

// serviceServer is a hosted daemon with the real action module, whose one project has the
// service "dev" with mark as further fields. Its processes are fakes.
func serviceServer(t *testing.T, mark string) (*server, *terminal.FakeSpawner) {
	t.Helper()
	spawner := terminal.NewFakeSpawner()
	needs := daemon.Module{Name: "action-needs", Order: daemon.OrderEnv, Init: func(d *daemon.Deps) error {
		db, _ := daemon.Lookup[*sql.DB](d)
		terminals, err := terminal.New(terminal.Config{DB: db, Spawner: spawner})
		if err != nil {
			return err
		}
		d.OnStop(func() error { return terminals.Shutdown(context.Background()) })
		return errors.Join(daemon.Provide(d, terminals), daemon.Provide(d, &env.Service{}),
			daemon.Provide[audit.Recorder](d, audit.New(db, clock.Real{})), daemon.Provide(d, redact.New()))
	}}
	s := startServer(t, hostedConfig, registered(t, "gitops"), needs, registered(t, "action"))
	dir := t.TempDir()
	file := `{"actions":[{"id":"dev","kind":"service","command":"serve"` + mark + `}]}`
	if err := os.WriteFile(filepath.Join(dir, brand.ProjectFile), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	s.exec(`UPDATE projects SET path = ?`, dir)
	return s, spawner
}

// serviceCall calls a service.* method on "dev" in the main checkout and returns the answer.
func (s *server) serviceCall(method string) []byte {
	s.t.Helper()
	router, ok := daemon.Lookup[*rpc.Router](s.deps)
	if !ok {
		s.t.Fatal("no router")
	}
	return router.Serve(context.Background(), admin{},
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{"project_id":"`+projectID+
			`","action_id":"dev","root":"main"}}`))
}

func TestF32_2_aMarkedServiceKeepsTheDaemonUpUntilItIsStopped(t *testing.T) {
	s, spawner := serviceServer(t, `,"keep_alive":true`)
	if out := s.serviceCall("service.start"); !bytes.Contains(out, []byte(`"state":"running"`)) {
		t.Fatalf("service.start = %s", out)
	}
	waitChecks(t, s.deps, "a service marked keep-alive is running")
	s.stays(2 * atFifteen)

	proc := spawner.Proc(0)
	answered := make(chan []byte, 1)
	go func() { answered <- s.serviceCall("service.stop") }()
	for deadline := time.Now().Add(wait); !bytes.Contains(proc.Input(), []byte{3}); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the service was not interrupted")
		}
	}
	proc.Exit(130)
	select {
	case out := <-answered:
		if !bytes.Contains(out, []byte(`"state":"stopped"`)) {
			t.Fatalf("service.stop = %s", out)
		}
	case <-time.After(wait):
		t.Fatal("service.stop did not return")
	}
	waitChecks(t, s.deps, "")
	s.exits(atFifteen)
}

func TestF32_2_aServiceWithoutTheMarkDoesNotKeepTheDaemonUp(t *testing.T) {
	s, spawner := serviceServer(t, "")
	if out := s.serviceCall("service.start"); !bytes.Contains(out, []byte(`"state":"running"`)) {
		t.Fatalf("service.start = %s", out)
	}
	if n := spawner.Count(); n != 1 {
		t.Fatalf("%d processes, want 1", n)
	}
	waitChecks(t, s.deps, "")
	s.exits(atFifteen)
}

func TestF32_theIdleTimeIsTheOneOfTheConfig(t *testing.T) {
	s := startServer(t, `{"hosted":true,"idle_stop_minutes":30}`)
	s.exits(int(30*time.Minute/hosted.IdleLook) + 1)
}

// registered is the module that wire_<name>.go registers under name.
func registered(t *testing.T, name string) daemon.Module {
	t.Helper()
	for _, m := range daemon.Registered() {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("no module %q", name)
	return daemon.Module{}
}

// waitChecks waits until what the modules registered says want: the reason of the first
// busy check, "" when none is busy.
func waitChecks(t *testing.T, d *daemon.Deps, want string) {
	t.Helper()
	for deadline := time.Now().Add(wait); ; time.Sleep(time.Millisecond) {
		checks := daemon.RegisteredChecks(d)
		if len(checks) == 0 {
			t.Fatal("no module registered a check")
		}
		got := ""
		for _, check := range checks {
			if reason, busy := check(); busy {
				got = reason
				break
			}
		}
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the registered checks say %q, want %q", got, want)
		}
	}
}

// admin is a caller without a connection, so that nothing but its job keeps the server up.
type admin struct{}

func (admin) Pairing() bool                { return false }
func (admin) Role() rpc.Role               { return rpc.RoleOwner }
func (admin) Revoked() bool                { return false }
func (admin) MemberID() string             { return memberID }
func (admin) DeviceID() string             { return "01JDDDDDDDDDDDDDDDDDDDDDDD" }
func (admin) HasProjectAccess(string) bool { return true }

// A job of a real module, registered by its wire file, keeps the daemon up until it ends:
// a git.fetch from a remote that does not answer.
func TestF32_aRunningJobKeepsTheDaemonUp(t *testing.T) {
	t.Setenv("NO_PROXY", "127.0.0.1")
	t.Setenv("no_proxy", "127.0.0.1")
	s := startServer(t, hostedConfig, registered(t, "gitops"))

	release := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.NotFound(w, r)
	}))
	answer := sync.OnceFunc(func() { close(release) })
	t.Cleanup(remote.Close)
	t.Cleanup(answer) // runs first: Close waits for the handler

	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", remote.URL + "/r.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
	}
	s.exec(`UPDATE projects SET path = ?`, repo)

	router, ok := daemon.Lookup[*rpc.Router](s.deps)
	if !ok {
		t.Fatal("no router")
	}
	out := router.Serve(context.Background(), admin{},
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"git.fetch","params":{"project_id":"`+projectID+`","root":"main"}}`))
	if !bytes.Contains(out, []byte(`"job_id"`)) {
		t.Fatalf("git.fetch = %s", out)
	}
	waitChecks(t, s.deps, "a job is running")
	s.stays(2 * atFifteen)
	answer()
	waitChecks(t, s.deps, "")
	s.exits(atFifteen)
}

// The upload channel of wire_fs.go is counted while its handler runs, and registered.
func TestF32_anUploadOnTheWireIsBusy(t *testing.T) {
	rig := harness.Start(t, harness.Options{Modules: []daemon.Module{registered(t, "project"), registered(t, "fs")}})
	owner := rig.PairOwner(t)
	if _, err := rig.DB.Exec(`INSERT INTO projects (id, slug, name, path, adopted, default_branch, created_at)
		VALUES (?, 'p', 'P', ?, 1, 'main', 1)`, projectID, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := owner.Client.Call(ctx, "fs.upload.begin",
		map[string]any{"project_id": projectID, "root": "main", "path": "up.bin", "size": 8, "offset": 0}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Upload string `json:"upload"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Upload == "" {
		t.Fatalf("fs.upload.begin gave no upload: %v", err)
	}
	waitChecks(t, rig.Deps, "")

	ch, err := owner.Client.OpenChannel(ctx, "upload", res.Upload)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.Write(ctx, []byte("half")); err != nil {
		t.Fatal(err)
	}
	waitChecks(t, rig.Deps, "an upload is running")
	if err := ch.Write(ctx, []byte("rest")); err != nil {
		t.Fatal(err)
	}
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	waitChecks(t, rig.Deps, "")
}

func TestF32_noStopWhenNotHostedOrTurnedOff(t *testing.T) {
	for _, config := range []string{`{}`, `{"hosted":false,"idle_stop_minutes":1}`, `{"hosted":true,"idle_stop_minutes":0}`} {
		s := startServer(t, config)
		if n := s.clk.Pending(); n != 0 {
			t.Errorf("%s: %d timers armed", config, n)
		}
	}
}
