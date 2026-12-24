// Running one statement: the read-only session, the limits, the values and the pools.

package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// The limits of one statement and of the pools.
const (
	maxRows        = 1000
	maxResultBytes = 2 << 20
	maxCellBytes   = 4 << 10
	queryTimeout   = 60 * time.Second
	// cancelGrace is how long a cancelled statement has to end before its connection is cut.
	cancelGrace    = 5 * time.Second
	connectTimeout = 10 * time.Second
	controlTimeout = 10 * time.Second
	idleClose      = 5 * time.Minute
	poolSize       = 3
	auditRunes     = 200
	maxSafeInteger = 1<<53 - 1 // the largest integer every JSON reader keeps exactly
)

var (
	errTooLong = &rpc.Error{Code: -32000, DataCode: "resource_exhausted",
		Message: "The query ran for more than 60 seconds and was cancelled."}
	errCancelled = &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: "The query was cancelled."}
	errNoQuery   = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "No such query is running."}
	errQueryID   = &rpc.Error{Code: -32000, DataCode: "conflict", Message: "A query with this id is already running."}
	errEmpty     = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "There is no statement to run."}
	errEngine    = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "This database engine is not supported."}
	errSSLMode   = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "This SSL mode is not supported."}
)

// Result is what a statement gave, as db.query returns it.
type Result struct {
	Columns      []string `json:"columns"`
	Rows         [][]any  `json:"rows"`
	ElapsedMS    int64    `json:"elapsed_ms"`
	Truncated    bool     `json:"truncated"`
	RowsAffected *int64   `json:"rows_affected"`
}

// engine is one database product. What open returns is passed to the other calls and
// closed by its owner.
type engine interface {
	// open connects. A readOnly connection cannot write, whatever is sent over it.
	open(ctx context.Context, c Conn, readOnly bool) (io.Closer, error)
	query(ctx context.Context, open io.Closer, queryID, statement string) (Result, error)
	schemas(ctx context.Context, open io.Closer) ([]Schema, error)
	rows(ctx context.Context, open io.Closer, page Page) (Rows, error)
	cancel(ctx context.Context, open io.Closer, queryID string) error
}

// Statement is one db.query: what to run, where, and for whom.
type Statement struct {
	Conn     Conn
	Remote   bool // a saved remote connection, not a local database
	Unlocked bool // this member holds a running unlock of this connection
	Role     rpc.Role
	MemberID string
	DeviceID string
	QueryID  string // "" when the caller does not want to cancel
	SQL      string
}

// Run runs one statement. A viewer, and anyone on a remote connection that is not
// unlocked, is locked: the text is checked and the session is read-only.
func (s *Service) Run(ctx context.Context, st Statement) (Result, error) {
	if !s.cfg.Features.On(feature.DB) {
		return Result{}, errUnavailable
	}
	e, ok := s.engines[st.Conn.Engine]
	if !ok {
		return Result{}, errEngine
	}
	locked := st.Role < rpc.RoleMember || (st.Remote && !st.Unlocked)
	if locked {
		if err := checkRead(st.Conn.Engine, st.SQL); err != nil {
			return Result{}, err
		}
	} else if strings.TrimSpace(st.SQL) == "" {
		return Result{}, errEmpty
	}

	ctx, done, err := s.pools.track(ctx, st.DeviceID, st.Conn.ID, st.QueryID)
	if err != nil {
		return Result{}, err
	}
	defer done()

	if !locked && st.Remote {
		if s.cfg.Audit == nil {
			return Result{}, errUnavailable
		}
		err := s.cfg.Audit.Record(ctx, audit.Entry{
			MemberID: st.MemberID, DeviceID: st.DeviceID, Action: "db.write", Target: st.Conn.ID,
			Detail: map[string]string{"statement": auditText(st.SQL)},
		})
		if err != nil {
			return Result{}, fmt.Errorf("db: audit db.write: %w", err)
		}
	}

	for attempt := 0; ; attempt++ {
		sess, reused, release, err := s.pools.acquire(ctx, s.cfg.Clock, e, st.Conn, locked)
		if err != nil {
			if ctx.Err() != nil {
				return Result{}, context.Cause(ctx)
			}
			return Result{}, dbError(err)
		}
		res, err := e.query(ctx, sess, st.QueryID, st.SQL)
		release()
		// A kept connection may have been closed by the server. BEGIN failed, so the
		// statement was not sent and a new connection may take it.
		var begin *beginError
		if attempt == 0 && reused && errors.As(err, &begin) && ctx.Err() == nil {
			continue
		}
		return res, dbError(err)
	}
}

// Cancel stops the query that this device started with queryID on the connection.
func (s *Service) Cancel(deviceID, connectionID, queryID string) error {
	s.pools.mu.Lock()
	defer s.pools.mu.Unlock()
	for r := range s.pools.running {
		if queryID != "" && r.deviceID == deviceID && r.connectionID == connectionID && r.queryID == queryID {
			r.cancel(errCancelled)
			return nil
		}
	}
	return errNoQuery
}

// auditText is the start of a statement as the audit log keeps it. A statement that names a
// password is cut before its first literal.
func auditText(statement string) string {
	l := lower(statement)
	if strings.Contains(l, "password") || strings.Contains(l, "identified") {
		if i := strings.IndexAny(statement, "'\"$"); i >= 0 {
			statement = statement[:i] + "***"
		}
	}
	n := 0
	for i := range statement {
		if n == auditRunes {
			return statement[:i]
		}
		n++
	}
	return statement
}

// beginError is a failure to start the transaction, before the statement was sent.
type beginError struct{ err error }

func (e *beginError) Error() string { return e.err.Error() }
func (e *beginError) Unwrap() error { return e.err }

// dbError gives the caller the database's own words. It is never logged.
func dbError(err error) error {
	var own *rpc.Error
	var pg *pgconn.PgError
	var my *mysql.MySQLError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &own):
		return own
	case errors.Is(err, context.Canceled):
		return err
	case errors.As(err, &pg):
		return &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: cutText(pg.Message)}
	case errors.As(err, &my):
		return &rpc.Error{Code: -32000, DataCode: "failed_precondition", Message: cutText(my.Message)}
	}
	return &rpc.Error{Code: -32000, DataCode: "unavailable", Message: cutText("The database connection failed: " + err.Error())}
}

// dbConn is one connection to a server.
type dbConn interface {
	// control sends a statement of this package: BEGIN, COMMIT, ROLLBACK or SET.
	control(ctx context.Context, statement string) error
	// run sends statement, as one statement, and gives its rows to sink. When sink wants no
	// more, the connection is cut. affected is nil for a statement that only returns rows.
	run(ctx context.Context, statement string, out sink) (affected *int64, err error)
	// interrupt stops at the server what run is doing. It may be called while run runs.
	interrupt(ctx context.Context) error
	healthy() bool
	Close() error
}

type sink interface {
	columns(names []string)
	row(values []any) (more bool)
}

type dialer func(ctx context.Context, c Conn, readOnly bool) (dbConn, error)

// dialect is what differs between the products in how a transaction is run.
type dialect struct {
	lockSession           string // sent first on a read-only connection; "" when dialing does it
	beginRead, beginWrite string
}

var (
	// PostgreSQL gets default_transaction_read_only with the startup message, see pgConfig.
	postgresDialect = dialect{beginRead: "BEGIN READ ONLY", beginWrite: "BEGIN"}
	mysqlDialect    = dialect{
		lockSession: "SET SESSION TRANSACTION READ ONLY",
		beginRead:   "START TRANSACTION READ ONLY", beginWrite: "START TRANSACTION",
	}
)

// postgresEngine and mysqlEngine dial with their driver when dial is nil.
type postgresEngine struct{ dial dialer }

type mysqlEngine struct{ dial dialer }

func (e postgresEngine) open(ctx context.Context, c Conn, readOnly bool) (io.Closer, error) {
	dial := e.dial
	if dial == nil {
		dial = dialPostgres
	}
	return openSession(ctx, postgresDialect, dial, c, readOnly)
}

func (postgresEngine) query(ctx context.Context, open io.Closer, queryID, statement string) (Result, error) {
	return querySession(ctx, open, queryID, statement)
}

func (postgresEngine) cancel(_ context.Context, open io.Closer, queryID string) error {
	return cancelSession(open, queryID)
}

func (e mysqlEngine) open(ctx context.Context, c Conn, readOnly bool) (io.Closer, error) {
	dial := e.dial
	if dial == nil {
		dial = dialMySQL
	}
	return openSession(ctx, mysqlDialect, dial, c, readOnly)
}

func (mysqlEngine) query(ctx context.Context, open io.Closer, queryID, statement string) (Result, error) {
	return querySession(ctx, open, queryID, statement)
}

func (mysqlEngine) cancel(_ context.Context, open io.Closer, queryID string) error {
	return cancelSession(open, queryID)
}

// session is what open returns. One statement runs on it at a time.
type session struct {
	conn     dbConn
	dialect  dialect
	readOnly bool
	clk      clock.Clock
	broken   bool // not to be used again

	mu      sync.Mutex // guards queryID and stop
	queryID string
	stop    context.CancelCauseFunc
}

func (s *session) Close() error { return s.conn.Close() }

func openSession(ctx context.Context, d dialect, dial dialer, c Conn, readOnly bool) (io.Closer, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	conn, err := dial(ctx, c, readOnly)
	if err != nil {
		return nil, err
	}
	if readOnly && d.lockSession != "" {
		if err := conn.control(ctx, d.lockSession); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return &session{conn: conn, dialect: d, readOnly: readOnly, clk: clock.Real{}}, nil
}

func cancelSession(open io.Closer, queryID string) error {
	s, ok := open.(*session)
	if !ok {
		return errUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop == nil || s.queryID != queryID {
		return errNoQuery
	}
	s.stop(errCancelled)
	return nil
}

// querySession runs statement in its own transaction: rolled back on a read-only session,
// committed on the other.
func querySession(ctx context.Context, open io.Closer, queryID, statement string) (Result, error) {
	s, ok := open.(*session)
	if !ok {
		return Result{}, errUnavailable
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	s.mu.Lock()
	s.queryID, s.stop = queryID, stop
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.queryID, s.stop = "", nil
		s.mu.Unlock()
	}()

	start := s.clk.Now()
	begin := s.dialect.beginWrite
	if s.readOnly {
		begin = s.dialect.beginRead
	}
	bctx, cancel := context.WithTimeout(ctx, controlTimeout)
	err := s.conn.control(bctx, begin)
	cancel()
	if err != nil {
		s.broken = true
		return Result{}, &beginError{err}
	}

	out := &collector{drain: !s.readOnly, result: Result{Columns: []string{}, Rows: [][]any{}}}
	affected, err := s.runLimited(ctx, statement, out)
	if err == nil && ctx.Err() != nil && !s.readOnly {
		err = context.Cause(ctx) // cancelled before the commit: the write is not kept
	}
	if err != nil {
		s.end(ctx, "ROLLBACK")
		return Result{}, err
	}
	switch {
	case s.readOnly && out.result.Truncated:
		s.broken = true // the connection was cut with rows unread
	case s.readOnly:
		s.end(ctx, "ROLLBACK")
	default:
		if err := s.end(ctx, "COMMIT"); err != nil {
			return Result{}, err
		}
		out.result.RowsAffected = affected
	}
	out.result.ElapsedMS = s.clk.Now().Sub(start).Milliseconds()
	return out.result, nil
}

// end ends the transaction, also when the caller has gone.
func (s *session) end(ctx context.Context, statement string) error {
	if s.broken || !s.conn.healthy() {
		s.broken = true
		return errors.New("the connection was closed")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), controlTimeout)
	defer cancel()
	err := s.conn.control(ctx, statement)
	if err != nil {
		s.broken = true
	}
	return err
}

// runLimited runs statement until it ends, 60 seconds pass or ctx is cancelled. In the last
// two cases it cancels the statement at the server. Its goroutine has ended when it returns.
func (s *session) runLimited(ctx context.Context, statement string, out sink) (*int64, error) {
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	dctx, cut := context.WithCancel(context.WithoutCancel(ctx))
	defer cut()
	limit := s.clk.NewTimer(queryTimeout)
	defer limit.Stop()

	var affected *int64
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		affected, err = s.conn.run(dctx, statement, out)
	}()

	var why error
	select {
	case <-done:
		return affected, err
	case <-limit.C():
		why = errTooLong
	case <-ctx.Done():
		why = context.Cause(ctx)
	}
	s.broken = true // a late cancel must not hit the next statement
	grace := s.clk.NewTimer(cancelGrace)
	defer grace.Stop()
	ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelGrace)
	defer cancel()
	_ = s.conn.interrupt(ictx)
	select {
	case <-done:
	case <-grace.C():
		cut()
		<-done
	}
	return nil, why
}

// collector keeps the rows of a result within the limits. With drain it goes on reading
// past them, so that a write is finished.
type collector struct {
	result Result
	size   int
	drain  bool
}

func (c *collector) columns(names []string) {
	c.result.Columns = append([]string{}, names...)
}

func (c *collector) row(values []any) bool {
	if c.result.Truncated || len(c.result.Rows) == maxRows {
		c.result.Truncated = true
		return c.drain
	}
	row := make([]any, len(values))
	for i, v := range values {
		row[i] = jsonValue(v)
	}
	encoded, err := json.Marshal(row)
	if err != nil || c.size+len(encoded)+1 > maxResultBytes {
		c.result.Truncated = true
		return c.drain
	}
	c.size += len(encoded) + 1
	c.result.Rows = append(c.result.Rows, row)
	return true
}

// jsonValue is v as JSON holds it exactly: what a number cannot keep becomes text.
func jsonValue(v any) any {
	switch v := v.(type) {
	case nil, bool:
		return v
	case int64:
		if v > maxSafeInteger || v < -maxSafeInteger {
			return strconv.FormatInt(v, 10)
		}
		return v
	case uint64:
		if v > maxSafeInteger {
			return strconv.FormatUint(v, 10)
		}
		return v
	case float32:
		return jsonFloat(float64(v), 32)
	case float64:
		return jsonFloat(v, 64)
	case time.Time:
		return v.Format(time.RFC3339Nano)
	case []byte:
		return hexText(v)
	case string:
		return cutText(v)
	}
	return cutText(fmt.Sprint(v))
}

func jsonFloat(f float64, bits int) any {
	text := strconv.FormatFloat(f, 'g', -1, bits)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return text
	}
	return json.Number(text)
}

// cutText cuts a cell at 4 KiB, between two characters, and marks the cut.
func cutText(s string) string {
	if len(s) <= maxCellBytes {
		return s
	}
	n := maxCellBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// hexText is a byte string as hex with its length, cut like any cell.
func hexText(b []byte) string {
	shown, mark := b, ""
	if len(b) > maxCellBytes/2 {
		shown, mark = b[:maxCellBytes/2], "…"
	}
	return fmt.Sprintf(`\x%s%s (%d bytes)`, hex.EncodeToString(shown), mark, len(b))
}

// poolSet holds the open pools of the connections and the queries that run. A locked and an
// unlocked use never share a pool, and a connection that could write is not kept.
type poolSet struct {
	mu      sync.Mutex
	pools   map[poolKey]*pool
	running map[*runningQuery]struct{}
	closed  bool
}

type poolKey struct {
	connectionID string
	readOnly     bool
}

type pool struct {
	settings [sha256.Size]byte // of the connection the pool was made for
	slots    chan struct{}
	idle     []*session
	users    int
	timer    clock.Timer
	uses     int // counts releases, so that an old timer does nothing
}

type runningQuery struct {
	deviceID, connectionID, queryID string
	cancel                          context.CancelCauseFunc
}

// track makes a query cancellable until done is called.
func (p *poolSet) track(ctx context.Context, deviceID, connectionID, queryID string) (context.Context, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, nil, errUnavailable
	}
	for r := range p.running {
		if queryID != "" && r.deviceID == deviceID && r.queryID == queryID {
			return nil, nil, errQueryID
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	r := &runningQuery{deviceID: deviceID, connectionID: connectionID, queryID: queryID, cancel: cancel}
	if p.running == nil {
		p.running = map[*runningQuery]struct{}{}
	}
	p.running[r] = struct{}{}
	return ctx, func() {
		p.mu.Lock()
		delete(p.running, r)
		p.mu.Unlock()
		cancel(nil)
	}, nil
}

func settingsOf(c Conn) [sha256.Size]byte {
	return sha256.Sum256(fmt.Appendf(nil, "%q %q %d %q %q %q %q",
		c.Engine, c.Host, c.Port, c.Database, c.Username, c.SSLMode, c.Password()))
}

// acquire gives a session for c, a kept one or a new one, and the call that returns it.
func (p *poolSet) acquire(ctx context.Context, clk clock.Clock, e engine, c Conn, readOnly bool) (*session, bool, func(), error) {
	key, settings := poolKey{c.ID, readOnly}, settingsOf(c)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, false, nil, errUnavailable
	}
	pl := p.pools[key]
	var stale []*session
	if pl == nil || pl.settings != settings {
		if pl != nil {
			stale, pl.idle = pl.idle, nil
		}
		pl = &pool{settings: settings, slots: make(chan struct{}, poolSize)}
		if p.pools == nil {
			p.pools = map[poolKey]*pool{}
		}
		p.pools[key] = pl
	}
	pl.users++
	if pl.timer != nil {
		pl.timer.Stop()
		pl.timer = nil
	}
	p.mu.Unlock()
	closeAll(stale)

	select {
	case pl.slots <- struct{}{}:
	case <-ctx.Done():
		p.put(clk, key, pl, nil)
		return nil, false, nil, context.Cause(ctx)
	}

	var sess *session
	p.mu.Lock()
	if n := len(pl.idle); n > 0 {
		sess, pl.idle = pl.idle[n-1], pl.idle[:n-1]
	}
	p.mu.Unlock()
	reused := sess != nil
	if !reused {
		open, err := e.open(ctx, c, readOnly)
		if err == nil {
			var ok bool
			if sess, ok = open.(*session); !ok {
				err = errUnavailable
			}
		}
		if err != nil {
			<-pl.slots
			p.put(clk, key, pl, nil)
			return nil, false, nil, err
		}
		sess.clk = clk
	}
	return sess, reused, func() {
		<-pl.slots
		p.put(clk, key, pl, sess)
	}, nil
}

// put ends one use of a pool. It keeps sess if it may be used again, and starts the idle
// time when nothing uses the pool.
func (p *poolSet) put(clk clock.Clock, key poolKey, pl *pool, sess *session) {
	p.mu.Lock()
	pl.users--
	current := !p.closed && p.pools[key] == pl
	var drop []*session
	if sess != nil {
		if current && sess.readOnly && !sess.broken && sess.conn.healthy() {
			pl.idle = append(pl.idle, sess)
		} else {
			drop = append(drop, sess)
		}
	}
	if current && pl.users == 0 {
		pl.uses++
		uses := pl.uses
		pl.timer = clk.AfterFunc(idleClose, func() { p.expire(key, pl, uses) })
	}
	p.mu.Unlock()
	closeAll(drop)
}

func (p *poolSet) expire(key poolKey, pl *pool, uses int) {
	p.mu.Lock()
	if p.pools[key] != pl || pl.users != 0 || pl.uses != uses {
		p.mu.Unlock()
		return
	}
	delete(p.pools, key)
	idle := pl.idle
	pl.idle = nil
	p.mu.Unlock()
	closeAll(idle)
}

// close cancels the running queries and closes every kept connection.
func (p *poolSet) close() {
	p.mu.Lock()
	p.closed = true
	for r := range p.running {
		r.cancel(errCancelled)
	}
	var idle []*session
	for _, pl := range p.pools {
		if pl.timer != nil {
			pl.timer.Stop()
		}
		idle = append(idle, pl.idle...)
		pl.idle = nil
	}
	p.pools = nil
	p.mu.Unlock()
	closeAll(idle)
}

func closeAll(sessions []*session) {
	for _, s := range sessions {
		_ = s.Close()
	}
}

// PostgreSQL, over pgconn: results come as the server's own text.

// pgConfig is the connection settings for c. Nothing of them comes from the daemon's
// environment that c itself names.
func pgConfig(c Conn, readOnly bool) (*pgconn.Config, error) {
	mode := c.SSLMode
	switch mode {
	case "":
		mode = "prefer"
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return nil, errSSLMode
	}
	port := c.Port
	if port == 0 {
		port = 5432
	}
	quote := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace
	cfg, err := pgconn.ParseConfig(fmt.Sprintf("host='%s' port=%d user='%s' dbname='%s' sslmode=%s",
		quote(c.Host), port, quote(c.Username), quote(c.Database), mode))
	if err != nil {
		return nil, err
	}
	cfg.Password = c.Password()
	cfg.ConnectTimeout = connectTimeout
	cfg.RuntimeParams = map[string]string{
		"client_encoding":             "UTF8",
		"standard_conforming_strings": "on",
		"bytea_output":                "hex",
	}
	if readOnly {
		// Sent with the startup message: the session is read-only before any statement.
		cfg.RuntimeParams["default_transaction_read_only"] = "on"
	}
	return cfg, nil
}

type pgSession struct{ conn *pgconn.PgConn }

func dialPostgres(ctx context.Context, c Conn, readOnly bool) (dbConn, error) {
	cfg, err := pgConfig(c, readOnly)
	if err != nil {
		return nil, err
	}
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &pgSession{conn}, nil
}

func (p *pgSession) control(ctx context.Context, statement string) error {
	return p.conn.Exec(ctx, statement).Close()
}

// run uses the extended protocol, in which the server takes one statement only.
func (p *pgSession) run(ctx context.Context, statement string, out sink) (*int64, error) {
	rr := p.conn.ExecParams(ctx, statement, nil, nil, nil, nil)
	fields := rr.FieldDescriptions()
	named := false
	name := func() {
		if named {
			return
		}
		named = true
		fields = rr.FieldDescriptions()
		names := make([]string, len(fields))
		for i, f := range fields {
			names[i] = f.Name
		}
		out.columns(names)
	}
	for rr.NextRow() {
		name()
		raw := rr.Values()
		values := make([]any, len(raw))
		for i, v := range raw {
			values[i] = pgValue(fields[i].DataTypeOID, v)
		}
		if !out.row(values) {
			ictx, cancel := context.WithTimeout(ctx, cancelGrace)
			defer cancel()
			_ = p.interrupt(ictx)
			_ = p.Close()
			return nil, nil
		}
	}
	name()
	tag, err := rr.Close()
	if err != nil {
		return nil, err
	}
	if len(fields) > 0 && !tag.Insert() && !tag.Update() && !tag.Delete() {
		return nil, nil
	}
	n := tag.RowsAffected()
	return &n, nil
}

// pgValue turns the server's text of a value into a number, a boolean or bytes where the
// type says so. Everything else stays the text it is.
func pgValue(oid uint32, v []byte) any {
	if v == nil {
		return nil
	}
	text := string(v)
	switch oid {
	case 16: // bool
		return text == "t"
	case 20, 21, 23, 26: // int8, int2, int4, oid
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n
		}
	case 700: // float4
		if f, err := strconv.ParseFloat(text, 32); err == nil {
			return float32(f)
		}
	case 701: // float8
		if f, err := strconv.ParseFloat(text, 64); err == nil {
			return f
		}
	case 17: // bytea
		if h, ok := strings.CutPrefix(text, `\x`); ok {
			if b, err := hex.DecodeString(h); err == nil {
				return b
			}
		}
	}
	return text
}

func (p *pgSession) interrupt(ctx context.Context) error { return p.conn.CancelRequest(ctx) }

func (p *pgSession) healthy() bool { return !p.conn.IsClosed() }

func (p *pgSession) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), cancelGrace)
	defer cancel()
	return p.conn.Close(ctx)
}

// MySQL, over the driver's connection, without database/sql and its own pool.

// mysqlConfig is the connection settings for c. It leaves several statements in one text
// and local files off, which is the driver's default.
func mysqlConfig(c Conn) (*mysql.Config, error) {
	cfg := mysql.NewConfig()
	switch c.SSLMode {
	case "disable":
	case "", "allow", "prefer", "preferred":
		cfg.TLSConfig = "preferred"
	case "require":
		cfg.TLSConfig = "skip-verify"
	case "verify-ca", "verify-full":
		cfg.TLSConfig = "true"
	default:
		return nil, errSSLMode
	}
	port := c.Port
	if port == 0 {
		port = 3306
	}
	cfg.User, cfg.Passwd, cfg.DBName = c.Username, c.Password(), c.Database
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(c.Host, strconv.Itoa(port))
	cfg.Timeout = connectTimeout
	cfg.Logger = &mysql.NopLogger{}
	return cfg, nil
}

type mysqlSession struct {
	conn      driver.Conn
	connector driver.Connector
	id        int64 // the server's id of this connection, for KILL QUERY
	closed    bool
}

// dialMySQL connects. openSession makes a read-only session so before anything else.
func dialMySQL(ctx context.Context, c Conn, _ bool) (dbConn, error) {
	cfg, err := mysqlConfig(c)
	if err != nil {
		return nil, err
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	conn, err := connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	m := &mysqlSession{conn: conn, connector: connector}
	if m.id, err = m.number(ctx, "SELECT CONNECTION_ID()"); err != nil {
		_ = m.Close()
		return nil, err
	}
	return m, nil
}

func mysqlExec(ctx context.Context, conn driver.Conn, statement string) error {
	e, ok := conn.(driver.ExecerContext)
	if !ok {
		return errUnavailable
	}
	_, err := e.ExecContext(ctx, statement, nil)
	return err
}

func (m *mysqlSession) control(ctx context.Context, statement string) error {
	return mysqlExec(ctx, m.conn, statement)
}

func (m *mysqlSession) query(ctx context.Context, statement string) (driver.Rows, error) {
	q, ok := m.conn.(driver.QueryerContext)
	if !ok {
		return nil, errUnavailable
	}
	return q.QueryContext(ctx, statement, nil)
}

// number reads the one number a statement of this package returns.
func (m *mysqlSession) number(ctx context.Context, statement string) (int64, error) {
	rows, err := m.query(ctx, statement)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		return 0, err
	}
	if b, ok := dest[0].([]byte); ok {
		return strconv.ParseInt(string(b), 10, 64)
	}
	return strconv.ParseInt(fmt.Sprint(dest[0]), 10, 64)
}

func (m *mysqlSession) run(ctx context.Context, statement string, out sink) (*int64, error) {
	rows, err := m.query(ctx, statement)
	if err != nil {
		return nil, err
	}
	names := rows.Columns()
	if len(names) == 0 {
		if err := rows.Close(); err != nil {
			return nil, err
		}
		n, err := m.number(ctx, "SELECT ROW_COUNT()")
		if err != nil {
			return nil, err
		}
		n = max(n, 0)
		return &n, nil
	}
	out.columns(names)
	binary := make([]bool, len(names))
	if types, ok := rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		for i := range binary {
			t := types.ColumnTypeDatabaseTypeName(i)
			binary[i] = strings.HasSuffix(t, "BLOB") || strings.HasSuffix(t, "BINARY") || t == "BIT" || t == "GEOMETRY"
		}
	}
	dest := make([]driver.Value, len(names))
	for {
		if err := rows.Next(dest); err != nil {
			if !errors.Is(err, io.EOF) {
				_ = rows.Close()
				return nil, err
			}
			break
		}
		values := make([]any, len(dest))
		for i, v := range dest {
			// The driver reuses the bytes on the next row.
			if b, ok := v.([]byte); ok && binary[i] {
				values[i] = bytes.Clone(b)
			} else if ok {
				values[i] = string(b)
			} else {
				values[i] = v
			}
		}
		if !out.row(values) {
			// Closing the rows would read all the rest, so the connection is cut.
			ictx, cancel := context.WithTimeout(ctx, cancelGrace)
			defer cancel()
			_ = m.interrupt(ictx)
			_ = m.Close()
			return nil, nil
		}
	}
	// A CALL can fail after its first result.
	if more, ok := rows.(driver.RowsNextResultSet); ok {
		for more.HasNextResultSet() {
			if err := more.NextResultSet(); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				_ = rows.Close()
				return nil, err
			}
		}
	}
	return nil, rows.Close()
}

func (m *mysqlSession) interrupt(ctx context.Context) error {
	other, err := m.connector.Connect(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = other.Close() }()
	return mysqlExec(ctx, other, "KILL QUERY "+strconv.FormatInt(m.id, 10))
}

func (m *mysqlSession) healthy() bool {
	v, ok := m.conn.(driver.Validator)
	return !m.closed && (!ok || v.IsValid())
}

func (m *mysqlSession) Close() error {
	if m.closed {
		return nil
	}
	m.closed = true
	return m.conn.Close()
}
