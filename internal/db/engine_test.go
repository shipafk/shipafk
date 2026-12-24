package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

// lockDB is a server behind the fake driver. A statement that calls add_row writes, and is
// refused when the session or the transaction is read-only, as a real server does.
type lockDB struct {
	mu          sync.Mutex
	conns       []*lockConn
	sent        []string // control statements and statements, in order
	rows        [][]any
	block       bool          // statements run until interrupted
	started     chan struct{} // one value per blocked statement
	interrupted int
}

type lockConn struct {
	db            *lockDB
	sessionLocked bool
	txnLocked     bool
	closed        bool
	stop          chan struct{}
}

func (f *lockDB) dial(engine string) dialer {
	return func(_ context.Context, _ Conn, readOnly bool) (dbConn, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		// PostgreSQL locks the session while dialing, MySQL with a statement afterwards.
		c := &lockConn{db: f, sessionLocked: readOnly && engine == enginePostgres, stop: make(chan struct{}, 1)}
		f.conns = append(f.conns, c)
		return c, nil
	}
}

func (c *lockConn) control(_ context.Context, statement string) error {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	c.db.sent = append(c.db.sent, statement)
	switch {
	case statement == "SET SESSION TRANSACTION READ ONLY":
		c.sessionLocked = true
	case strings.HasSuffix(statement, "READ ONLY"):
		c.txnLocked = true
	default:
		c.txnLocked = false
	}
	return nil
}

func (c *lockConn) run(ctx context.Context, statement string, out sink) (*int64, error) {
	c.db.mu.Lock()
	c.db.sent = append(c.db.sent, statement)
	rows, block := c.db.rows, c.db.block
	locked := c.sessionLocked || c.txnLocked
	c.db.mu.Unlock()
	writes := strings.Contains(statement, "add_row") || strings.HasPrefix(statement, "delete")
	if writes && locked {
		return nil, &pgconn.PgError{Code: "25006", Message: "cannot execute in a read-only transaction"}
	}
	if block {
		c.db.started <- struct{}{}
		select {
		case <-c.stop:
			return nil, errors.New("interrupted")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out.columns([]string{"v"})
	for _, r := range rows {
		if !out.row(r) {
			_ = c.Close()
			return nil, nil
		}
	}
	if writes {
		n := int64(3)
		return &n, nil
	}
	return nil, nil
}

func (c *lockConn) interrupt(context.Context) error {
	c.db.mu.Lock()
	c.db.interrupted++
	c.db.mu.Unlock()
	c.stop <- struct{}{}
	return nil
}

func (c *lockConn) healthy() bool {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	return !c.closed
}

func (c *lockConn) Close() error {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	c.closed = true
	return nil
}

func (f *lockDB) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

func (f *lockDB) dials() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

type lockAudit struct {
	entries []audit.Entry
	err     error
}

func (a *lockAudit) Record(_ context.Context, e audit.Entry) error {
	if a.err != nil {
		return a.err
	}
	a.entries = append(a.entries, e)
	return nil
}

type lockHarness struct {
	s     *Service
	db    *lockDB
	clk   *clock.Fake
	audit *lockAudit
}

func newLockHarness(t *testing.T) *lockHarness {
	t.Helper()
	h := &lockHarness{
		db:    &lockDB{started: make(chan struct{}, 8), rows: [][]any{{int64(1)}}},
		clk:   clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		audit: &lockAudit{},
	}
	s, err := New(Config{
		DB: &sql.DB{}, Clock: h.clk, IDs: &id.Generator{},
		Features: feature.New([]string{"db"}, nil), Audit: h.audit,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.engines[enginePostgres] = postgresEngine{dial: h.db.dial(enginePostgres)}
	s.engines[engineMySQL] = mysqlEngine{dial: h.db.dial(engineMySQL)}
	t.Cleanup(func() { _ = s.Close() })
	h.s = s
	return h
}

// remote is a member's statement on a locked remote connection.
func lockedRemote(engine, statement string) Statement {
	return Statement{
		Conn:   Conn{ID: "c1", Engine: engine, Host: "db.invalid"},
		Remote: true, Role: rpc.RoleMember, MemberID: "m1", DeviceID: "d1", SQL: statement,
	}
}

func lockDataCode(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.DataCode
	}
	return ""
}

func TestF26_3_lockedDeleteNeverReachesTheServer(t *testing.T) {
	for _, engine := range []string{enginePostgres, engineMySQL} {
		h := newLockHarness(t)
		_, err := h.s.Run(context.Background(), lockedRemote(engine, "delete from users"))
		if lockDataCode(err) != "failed_precondition" {
			t.Errorf("%s: got %v", engine, err)
		}
		if h.db.dials() != 0 || len(h.db.log()) != 0 {
			t.Errorf("%s: the server was reached: %d dials, %q", engine, h.db.dials(), h.db.log())
		}
		if len(h.audit.entries) != 0 {
			t.Errorf("%s: a refused statement was audited", engine)
		}
	}
}

func TestF26_refusedTextsNeverReachTheServer(t *testing.T) {
	h := newLockHarness(t)
	for _, c := range refusedTexts {
		for _, engine := range enginesOf(c.on) {
			if _, err := h.s.Run(context.Background(), lockedRemote(engine, c.sql)); err == nil {
				t.Errorf("%s ran %q", engine, c.sql)
			}
		}
	}
	if h.db.dials() != 0 {
		t.Errorf("%d dials", h.db.dials())
	}
}

func TestF26_readOnlySessionStopsAWriteTheCheckLetsThrough(t *testing.T) {
	const statement = "select add_row()"
	for engine, want := range map[string][]string{
		enginePostgres: {"BEGIN READ ONLY", statement, "ROLLBACK"},
		engineMySQL:    {"SET SESSION TRANSACTION READ ONLY", "START TRANSACTION READ ONLY", statement, "ROLLBACK"},
	} {
		if err := checkRead(engine, statement); err != nil {
			t.Fatalf("%s: the text check must pass for this test: %v", engine, err)
		}
		h := newLockHarness(t)
		_, err := h.s.Run(context.Background(), lockedRemote(engine, statement))
		if lockDataCode(err) != "failed_precondition" {
			t.Errorf("%s: got %v", engine, err)
		}
		if got := h.db.log(); !slices.Equal(got, want) {
			t.Errorf("%s: sent %q, want %q", engine, got, want)
		}
		if !h.db.conns[0].sessionLocked {
			t.Errorf("%s: the session is not read-only", engine)
		}
	}
}

// Each half of the session lock holds without the other.
func TestF26_sessionSettings(t *testing.T) {
	c := Conn{Engine: enginePostgres, Host: "db.invalid", Username: "u", Database: "d", SSLMode: "disable"}
	c.SetPassword("p")
	locked, err := pgConfig(c, true)
	if err != nil {
		t.Fatal(err)
	}
	if locked.RuntimeParams["default_transaction_read_only"] != "on" {
		t.Error("a locked session does not start read-only")
	}
	open, err := pgConfig(c, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := open.RuntimeParams["default_transaction_read_only"]; ok {
		t.Error("an unlocked session starts read-only")
	}
	if postgresDialect.beginRead != "BEGIN READ ONLY" || mysqlDialect.beginRead != "START TRANSACTION READ ONLY" {
		t.Error("a locked transaction is not read-only")
	}
	my, err := mysqlConfig(Conn{Engine: engineMySQL, Host: "db.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if my.MultiStatements || my.AllowAllFiles {
		t.Error("MySQL allows several statements or local files")
	}
	c.SSLMode = "nonsense"
	if _, err := pgConfig(c, true); !errors.Is(err, errSSLMode) {
		t.Errorf("postgres: got %v", err)
	}
	if _, err := mysqlConfig(c); !errors.Is(err, errSSLMode) {
		t.Errorf("mysql: got %v", err)
	}
}

func TestF26_viewersAreLockedAndMembersWriteLocally(t *testing.T) {
	h := newLockHarness(t)
	st := lockedRemote(enginePostgres, "delete from users")
	st.Remote, st.Role = false, rpc.RoleViewer
	st.Unlocked = true // an unlock never frees a viewer
	if _, err := h.s.Run(context.Background(), st); lockDataCode(err) != "failed_precondition" {
		t.Fatalf("viewer: got %v", err)
	}
	if h.db.dials() != 0 {
		t.Fatal("the viewer's write reached the server")
	}
	st.Role, st.Unlocked = rpc.RoleMember, false
	res, err := h.s.Run(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsAffected == nil || *res.RowsAffected != 3 {
		t.Errorf("rows affected: %v", res.RowsAffected)
	}
	if got, want := h.db.log(), []string{"BEGIN", st.SQL, "COMMIT"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	if len(h.audit.entries) != 0 {
		t.Error("a local write was audited")
	}
	if !h.db.conns[0].closed {
		t.Error("a connection that can write was kept")
	}
}

func TestF26_unlockedRemoteWriteIsAuditedFirst(t *testing.T) {
	h := newLockHarness(t)
	st := lockedRemote(enginePostgres, "delete from users where name = '"+strings.Repeat("é", 300)+"'")
	st.Unlocked = true
	if _, err := h.s.Run(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if len(h.audit.entries) != 1 {
		t.Fatalf("%d entries", len(h.audit.entries))
	}
	e := h.audit.entries[0]
	if e.Action != "db.write" || e.Target != "c1" || e.MemberID != "m1" || e.DeviceID != "d1" {
		t.Errorf("entry %+v", e)
	}
	if got := e.Detail["statement"]; len([]rune(got)) != 200 || !strings.HasPrefix(st.SQL, got) {
		t.Errorf("statement of %d characters", len([]rune(got)))
	}

	h = newLockHarness(t)
	h.audit.err = errors.New("disk full")
	if _, err := h.s.Run(context.Background(), st); err == nil {
		t.Fatal("ran without an audit entry")
	}
	if h.db.dials() != 0 {
		t.Error("the server was reached without an audit entry")
	}
}

func TestF26_auditKeepsNoPassword(t *testing.T) {
	got := auditText("alter user bob password 'hunter2'")
	if got != "alter user bob password ***" {
		t.Errorf("got %q", got)
	}
}

func TestF26_rowLimit(t *testing.T) {
	h := newLockHarness(t)
	h.db.rows = make([][]any, 1500)
	for i := range h.db.rows {
		h.db.rows[i] = []any{int64(i)}
	}
	res, err := h.s.Run(context.Background(), lockedRemote(enginePostgres, "select v from t"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1000 || !res.Truncated || res.RowsAffected != nil {
		t.Errorf("%d rows, truncated %v", len(res.Rows), res.Truncated)
	}
	if !h.db.conns[0].closed {
		t.Error("a connection with unread rows was kept")
	}

	h.db.rows = h.db.rows[:1000]
	res, err = h.s.Run(context.Background(), lockedRemote(enginePostgres, "select v from t"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1000 || res.Truncated {
		t.Errorf("exactly 1000: %d rows, truncated %v", len(res.Rows), res.Truncated)
	}
}

func TestF26_sizeLimit(t *testing.T) {
	h := newLockHarness(t)
	cell := strings.Repeat("x", 4000)
	h.db.rows = make([][]any, 900)
	for i := range h.db.rows {
		h.db.rows[i] = []any{cell}
	}
	res, err := h.s.Run(context.Background(), lockedRemote(enginePostgres, "select v from t"))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(res.Rows)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || len(res.Rows) == 0 || len(encoded) > maxResultBytes+1 {
		t.Errorf("%d rows, %d bytes, truncated %v", len(res.Rows), len(encoded), res.Truncated)
	}
}

func TestF26_values(t *testing.T) {
	h := newLockHarness(t)
	h.db.rows = [][]any{{
		int64(9223372036854775807), int64(-9223372036854775808), uint64(18446744073709551615),
		int64(42), []byte{0, 255}, nil, strings.Repeat("é", 3000), make([]byte, 10000),
	}}
	res, err := h.s.Run(context.Background(), lockedRemote(enginePostgres, "select v from t"))
	if err != nil {
		t.Fatal(err)
	}
	row := res.Rows[0]
	encoded, err := json.Marshal(row[:6])
	if err != nil {
		t.Fatal(err)
	}
	const want = `["9223372036854775807","-9223372036854775808","18446744073709551615",42,"\\x00ff (2 bytes)",null]`
	if string(encoded) != want {
		t.Errorf("got %s", encoded)
	}
	if text := row[6].(string); len(text) > maxCellBytes+len("…") || !strings.HasSuffix(text, "é…") {
		t.Errorf("long text is %d bytes", len(text))
	}
	if text := row[7].(string); !strings.HasSuffix(text, "… (10000 bytes)") {
		t.Error("long byte string has no sign or length")
	}
	if got := pgValue(20, []byte("9007199254740993")); jsonValue(got) != "9007199254740993" {
		t.Errorf("int8 lost digits: %v", got)
	}
	if got := pgValue(1700, []byte("0.10000000000000000001")); jsonValue(got) != "0.10000000000000000001" {
		t.Errorf("numeric lost digits: %v", got)
	}
}

// start runs a blocked statement and returns when the server has it.
func (h *lockHarness) start(st Statement) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := h.s.Run(context.Background(), st)
		done <- err
	}()
	<-h.db.started
	return done
}

func TestF26_timeLimitCancelsAtTheServer(t *testing.T) {
	h := newLockHarness(t)
	h.db.block = true
	done := h.start(lockedRemote(enginePostgres, "select v from t"))
	h.clk.Advance(59 * time.Second)
	select {
	case err := <-done:
		t.Fatalf("ended early: %v", err)
	default:
	}
	h.clk.Advance(time.Second)
	if err := <-done; !errors.Is(err, errTooLong) {
		t.Fatalf("got %v", err)
	}
	if h.db.interrupted != 1 || !h.db.conns[0].closed {
		t.Errorf("interrupted %d times, closed %v", h.db.interrupted, h.db.conns[0].closed)
	}
}

func TestF26_cancelWorksFromTheStartingDevice(t *testing.T) {
	h := newLockHarness(t)
	h.db.block = true
	st := lockedRemote(enginePostgres, "select v from t")
	st.QueryID = "q1"
	done := h.start(st)
	if err := h.s.Cancel("d2", "c1", "q1"); !errors.Is(err, errNoQuery) {
		t.Errorf("other device: %v", err)
	}
	if err := h.s.Cancel("d1", "c2", "q1"); !errors.Is(err, errNoQuery) {
		t.Errorf("other connection: %v", err)
	}
	if _, err := h.s.Run(context.Background(), st); !errors.Is(err, errQueryID) {
		t.Errorf("same id twice: %v", err)
	}
	if err := h.s.Cancel("d1", "c1", "q1"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, errCancelled) {
		t.Fatalf("got %v", err)
	}
	if h.db.interrupted != 1 {
		t.Errorf("interrupted %d times", h.db.interrupted)
	}
	if err := h.s.Cancel("d1", "c1", "q1"); !errors.Is(err, errNoQuery) {
		t.Errorf("after the end: %v", err)
	}
}

func TestF26_poolIsKeptAndClosedWhenIdle(t *testing.T) {
	h := newLockHarness(t)
	run := func(st Statement) {
		t.Helper()
		if _, err := h.s.Run(context.Background(), st); err != nil {
			t.Fatal(err)
		}
	}
	read := lockedRemote(enginePostgres, "select v from t")
	run(read)
	run(read)
	if h.db.dials() != 1 {
		t.Fatalf("%d dials for two reads", h.db.dials())
	}
	write := read
	write.Unlocked = true
	run(write)
	if h.db.dials() != 2 || h.db.conns[1].sessionLocked {
		t.Fatal("locked and unlocked use shared a connection")
	}
	h.clk.Advance(5 * time.Minute)
	if !h.db.conns[0].closed {
		t.Error("the idle connection is open")
	}
	run(read)
	if h.db.dials() != 3 {
		t.Errorf("%d dials", h.db.dials())
	}
}

func TestF26_switchOff(t *testing.T) {
	h := newLockHarness(t)
	h.s.cfg.Features = feature.New(nil, nil)
	if _, err := h.s.Run(context.Background(), lockedRemote(enginePostgres, "select 1")); lockDataCode(err) != "unavailable" {
		t.Errorf("got %v", err)
	}
	if h.db.dials() != 0 {
		t.Error("the server was reached")
	}
}
