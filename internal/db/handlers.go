// The db.* methods. The router has already checked the role, the access to the project and
// the proof of db.unlock. No handler logs its params.

package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/vault"
)

var (
	errUnlockMinutes = connectionError("invalid_argument", "An unlock lasts 1 to 15 minutes.")
	errUnlockLocal   = connectionError("failed_precondition", "Only a remote connection has a write lock.")
	errResultColumns = connectionError("resource_exhausted", "This result has too many columns to send. Select fewer of them.")
)

// Register registers the db.* methods on r, each behind the db switch, and the
// connection_id scope resolver. The project_id resolver is the one the terminal module sets.
func (s *Service) Register(r *rpc.Router) {
	r.SetResolver("connection_id", s.target)
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.cfg.Features.Wrap(feature.DB, h))
	}
	handle("db.connections.list", s.handleList)
	handle("db.connections.create", s.withUnlock(s.createConnection))
	handle("db.connections.update", s.withUnlock(s.updateConnection))
	handle("db.connections.delete", s.withUnlock(s.deleteConnection))
	handle("db.connections.test", s.withUnlock(s.testConnection))
	handle("db.local.start", s.localMethod(s.StartLocal))
	handle("db.local.stop", s.localMethod(s.StopLocal))
	handle("db.local.status", s.localMethod(s.LocalStatus))
	handle("db.schema", s.handleSchema)
	handle("db.table.rows", s.handleRows)
	handle("db.query", s.handleQuery)
	handle("db.query.cancel", s.handleCancel)
	handle("db.unlock", s.handleUnlock)
	handle("db.export", s.exportDatabase)
	handle("db.import", s.importDatabase)
}

// Secrets returns the database passwords of a project, local and remote, as they are and as
// they stand in a URL. It is the source "db" of the masker: nil when it cannot tell, and an
// empty list when there are none or the switch is off.
func (s *Service) Secrets(ctx context.Context, projectID string) []string {
	if !s.cfg.Features.On(feature.DB) || s.cfg.Vault == nil {
		return []string{}
	}
	values, err := s.cfg.Vault.Values(ctx, vault.Scope("project"), projectID)
	if err != nil {
		return nil
	}
	out := []string{}
	for key, value := range values {
		if !strings.HasPrefix(key, secretKey) && !strings.HasPrefix(key, "db:") {
			continue
		}
		out = append(out, value)
		for _, form := range []string{url.QueryEscape(value), url.PathEscape(value)} {
			if !slices.Contains(out, form) {
				out = append(out, form)
			}
		}
	}
	return out
}

// keyOf is the unlock a member can hold of a connection as its row is now.
func keyOf(r connectionRow, memberID string) unlockKey {
	return unlockKey{
		connectionID: r.ID, memberID: memberID,
		target: fmt.Sprintf("%q %d %q %q %q %q", valueOr(r.Host, ""), valueOr(r.Port, 0),
			valueOr(r.Database, ""), valueOr(r.Username, ""), valueOr(r.SSLMode, ""), valueOr(r.secretID, "")),
	}
}

// unlockedUntil is the caller's own unlock of a connection, nil when there is none.
func (s *Service) unlockedUntil(ctx context.Context, req *rpc.Request, connectionID string) *int64 {
	caller, ok := req.Principal.(rpc.Caller)
	if !ok || caller.Role() < rpc.RoleAdmin {
		return nil
	}
	r, err := s.connectionByID(ctx, connectionID)
	if err != nil {
		return nil // a deleted connection
	}
	return s.unlocks.until(keyOf(r, caller.MemberID()))
}

// withUnlock adds unlocked_until to the connection a handler returns, and forgets the kept
// schema of it, which may be of another server after a change.
func (s *Service) withUnlock(h rpc.Handler) rpc.Handler {
	return func(ctx context.Context, req *rpc.Request) (any, error) {
		out, err := h(ctx, req)
		if err != nil {
			return nil, err
		}
		if a, ok := out.(connectionAnswer); ok {
			if req.Method != "db.connections.test" {
				s.schema.clear(a.Connection.ID)
			}
			a.Connection.UnlockedUntil = s.unlockedUntil(ctx, req, a.Connection.ID)
			return a, nil
		}
		return out, nil
	}
}

// handleList serves db.connections.list. The databases of the project file get their rows
// first, and a local row whose entry has left the file is not listed.
func (s *Service) handleList(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	local, syncErr := s.SyncLocal(ctx, p.ProjectID)
	if syncErr != nil {
		s.log.Warn("db: the databases of the project file were not read", "project_id", p.ProjectID)
	}
	out, err := s.listConnections(ctx, req)
	if err != nil {
		return nil, err
	}
	list, ok := out.(connectionsAnswer)
	if !ok {
		return out, nil
	}
	if syncErr == nil {
		list.Connections = slices.DeleteFunc(list.Connections, func(c Connection) bool {
			return c.Kind == kindLocal && !slices.Contains(local, c.ID)
		})
	}
	for i := range list.Connections {
		list.Connections[i].UnlockedUntil = s.unlockedUntil(ctx, req, list.Connections[i].ID)
	}
	return list, nil
}

// localMethod serves db.local.start, stop and status.
func (s *Service) localMethod(do func(context.Context, string) (LocalInfo, error)) rpc.Handler {
	return func(ctx context.Context, req *rpc.Request) (any, error) {
		var p struct {
			ConnectionID string `json:"connection_id"`
		}
		if err := decodeParams(req, &p); err != nil {
			return nil, err
		}
		info, err := do(ctx, p.ConnectionID)
		if err != nil {
			return nil, err
		}
		return info, nil
	}
}

// console reads the row and the way to the database of a connection for the console. A local
// database counts as used until done is called.
func (s *Service) console(ctx context.Context, connectionID string) (r connectionRow, c Conn, done func(), err error) {
	if r, err = s.connectionByID(ctx, connectionID); err != nil {
		return r, c, nil, err
	}
	done = func() {}
	if r.Kind == kindLocal {
		done = s.Use(r.ProjectID)
	}
	if c, err = s.conn(ctx, r); err != nil {
		done()
		return r, c, nil, err
	}
	return r, c, done, nil
}

// gridHandle is a database opened for the schema and the grid. It keeps why a transaction
// could not start, which is what tells the member that the server cannot be reached.
type gridHandle struct {
	*sql.DB
	failed error
}

func (h *gridHandle) BeginTx(ctx context.Context, o *sql.TxOptions) (*sql.Tx, error) {
	tx, err := h.DB.BeginTx(ctx, o)
	h.failed = err
	return tx, err
}

// openGrid prepares the handle of c. Nothing is connected before the first transaction.
func openGrid(c Conn) (*gridHandle, error) {
	var connector driver.Connector
	switch c.Engine {
	case enginePostgres:
		cfg, err := pgConfig(c, true)
		if err != nil {
			return nil, err
		}
		cfg.DialFunc = dialerFor(c.SSLMode).DialContext
		connector = pgGridConnector{cfg}
	case engineMySQL:
		cfg, err := mysqlConfig(c)
		if err != nil {
			return nil, err
		}
		cfg.DialFunc = dialerFor(c.SSLMode).DialContext
		if connector, err = mysql.NewConnector(cfg); err != nil {
			return nil, err
		}
	default:
		return nil, errEngine
	}
	return &gridHandle{DB: sql.OpenDB(connector)}, nil
}

// handleSchema serves db.schema.
func (s *Service) handleSchema(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ConnectionID string `json:"connection_id"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	r, c, done, err := s.console(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}
	defer done()
	h, err := openGrid(c)
	if err != nil {
		return nil, dbError(err)
	}
	defer h.Close()
	schemas, err := s.cachedSchema(ctx, r.ID, c.Engine, h)
	if h.failed != nil {
		return nil, connectionError("failed_precondition", cleanDriverText(h.failed, c.Password()))
	}
	if err != nil {
		return nil, err
	}
	return struct {
		Schemas []Schema `json:"schemas"`
	}{schemas}, nil
}

// handleRows serves db.table.rows.
func (s *Service) handleRows(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ConnectionID string  `json:"connection_id"`
		Table        string  `json:"table"`
		Limit        int     `json:"limit"`
		Offset       int     `json:"offset"`
		OrderBy      *string `json:"order_by"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	_, c, done, err := s.console(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}
	defer done()
	e, ok := s.engines[c.Engine]
	if !ok {
		return nil, errEngine
	}
	h, err := openGrid(c)
	if err != nil {
		return nil, dbError(err)
	}
	defer h.Close()
	rows, err := e.rows(ctx, h, Page{Table: p.Table, Limit: p.Limit, Offset: p.Offset, OrderBy: p.OrderBy})
	if h.failed != nil {
		return nil, connectionError("failed_precondition", cleanDriverText(h.failed, c.Password()))
	}
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// handleQuery serves db.query. An owner or admin with a running unlock of their own writes
// over a remote connection; the context of such a write ends with the unlock.
func (s *Service) handleQuery(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ConnectionID string `json:"connection_id"`
		SQL          string `json:"sql"`
		QueryID      string `json:"query_id"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	caller, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errConnectionParams
	}
	r, c, done, err := s.console(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}
	defer done()
	st := Statement{
		Conn: c, Remote: r.Kind != kindLocal, Role: caller.Role(),
		MemberID: caller.MemberID(), DeviceID: caller.DeviceID(), QueryID: p.QueryID, SQL: p.SQL,
	}
	if st.Remote && st.Role >= rpc.RoleAdmin {
		if unlocked, end, ok := s.unlocks.use(ctx, keyOf(r, st.MemberID)); ok {
			defer end()
			ctx, st.Unlocked = unlocked, true
		}
	}
	res, err := s.Run(ctx, st)
	if st.Role >= rpc.RoleMember && (!st.Remote || st.Unlocked) {
		s.schema.clear(r.ID)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), errUnlockEnded) {
			return nil, errUnlockEnded
		}
		return nil, err
	}
	return fitResult(res)
}

// fitResult keeps the rows of a result that fit one control frame and marks it truncated.
// When not even the first row fits, its long cells are cut.
func fitResult(r Result) (Result, error) {
	size := func(v any) int {
		b, err := json.Marshal(v)
		if err != nil {
			return maxGridResult + 1
		}
		return len(b)
	}
	if size(r) <= maxGridResult {
		return r, nil
	}
	all := r.Rows
	r.Rows, r.Truncated = [][]any{}, true
	total := size(r)
	if total > maxGridResult {
		return Result{}, errResultColumns
	}
	for _, row := range all {
		if total += size(row) + 1; total > maxGridResult {
			break
		}
		r.Rows = append(r.Rows, row)
	}
	if len(r.Rows) > 0 || len(all) == 0 {
		return r, nil
	}
	for _, step := range gridCellSteps[1:] {
		row := slices.Clone(all[0])
		for i, v := range row {
			if text, ok := v.(string); ok {
				row[i] = gridCut(text, step)
			}
		}
		if size(r)+size(row) <= maxGridResult {
			r.Rows = append(r.Rows, row)
			break
		}
	}
	return r, nil
}

// handleCancel serves db.query.cancel.
func (s *Service) handleCancel(_ context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ConnectionID string `json:"connection_id"`
		QueryID      string `json:"query_id"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	caller, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errConnectionParams
	}
	if err := s.Cancel(caller.DeviceID(), p.ConnectionID, p.QueryID); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// handleUnlock serves db.unlock. The unlock is in the audit log before it exists.
func (s *Service) handleUnlock(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ConnectionID string `json:"connection_id"`
		Minutes      int    `json:"minutes"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	caller, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errConnectionParams
	}
	if p.Minutes < 1 || p.Minutes > maxUnlockMinutes {
		return nil, errUnlockMinutes
	}
	r, err := s.connectionByID(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}
	if r.Kind != kindRemote {
		return nil, errUnlockLocal
	}
	if s.cfg.Audit == nil {
		return nil, errUnavailable
	}
	if err := s.cfg.Audit.Record(ctx, audit.Entry{
		MemberID: caller.MemberID(), DeviceID: caller.DeviceID(), Action: "db.unlock", Target: r.ID,
		Detail: map[string]string{"minutes": strconv.Itoa(p.Minutes), "project_id": r.ProjectID},
	}); err != nil {
		return nil, fmt.Errorf("db: audit db.unlock: %w", err)
	}
	until, ok := s.unlocks.grant(s.cfg.Clock, s.deviceRevoked, keyOf(r, caller.MemberID()), caller.DeviceID(),
		time.Duration(p.Minutes)*time.Minute)
	if !ok {
		return nil, errUnavailable
	}
	return struct {
		UnlockedUntil int64 `json:"unlocked_until"`
	}{until.UnixMilli()}, nil
}

// deviceRevoked says whether a device may no longer keep an unlock. A device that cannot be
// read counts as revoked.
func (s *Service) deviceRevoked(deviceID string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	var revoked sql.NullInt64
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT revoked_at FROM devices WHERE id = ?`, deviceID).Scan(&revoked)
	return err != nil || revoked.Valid
}

// The schema and the grid read through database/sql. For PostgreSQL this is the least of a
// driver that they need, over pgconn: one read-only transaction and statements whose
// parameters and results are text.

type pgGridConnector struct{ cfg *pgconn.Config }

func (c pgGridConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := pgconn.ConnectConfig(ctx, c.cfg)
	if err != nil {
		return nil, err
	}
	return &pgGridConn{conn}, nil
}

func (pgGridConnector) Driver() driver.Driver { return nil }

type pgGridConn struct{ conn *pgconn.PgConn }

var errGridDriver = errors.New("db: the grid reads in read-only transactions only")

func (*pgGridConn) Prepare(string) (driver.Stmt, error) { return nil, errGridDriver }
func (*pgGridConn) Begin() (driver.Tx, error)           { return nil, errGridDriver }

func (c *pgGridConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	if !o.ReadOnly {
		return nil, errGridDriver
	}
	if err := c.conn.Exec(ctx, postgresDialect.beginRead).Close(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *pgGridConn) Commit() error   { return c.Rollback() } // there is nothing to keep
func (c *pgGridConn) Rollback() error { return c.control("ROLLBACK") }

func (c *pgGridConn) control(statement string) error {
	ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
	defer cancel()
	return c.conn.Exec(ctx, statement).Close()
}

func (c *pgGridConn) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), cancelGrace)
	defer cancel()
	return c.conn.Close(ctx)
}

func (c *pgGridConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	params := make([][]byte, len(args))
	for i, a := range args {
		if a.Value != nil {
			params[i] = fmt.Append(nil, a.Value) // the grid passes names and numbers
		}
	}
	res := c.conn.ExecParams(ctx, query, params, nil, nil, nil).Read()
	if res.Err != nil {
		return nil, res.Err
	}
	return &pgGridRows{fields: res.FieldDescriptions, rows: res.Rows}, nil
}

type pgGridRows struct {
	fields []pgconn.FieldDescription
	rows   [][][]byte
}

func (r *pgGridRows) Columns() []string {
	names := make([]string, len(r.fields))
	for i, f := range r.fields {
		names[i] = f.Name
	}
	return names
}

func (*pgGridRows) Close() error { return nil }

func (r *pgGridRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	for i, v := range r.rows[0] {
		dest[i] = pgGridValue(r.fields[i].DataTypeOID, v)
	}
	r.rows = r.rows[1:]
	return nil
}

// ColumnTypeDatabaseTypeName names the two types the grid treats on their own.
func (r *pgGridRows) ColumnTypeDatabaseTypeName(i int) string {
	switch r.fields[i].DataTypeOID {
	case 17:
		return "BYTEA"
	case 1700:
		return "NUMERIC"
	}
	return ""
}

func pgGridValue(oid uint32, v []byte) driver.Value {
	value := pgValue(oid, v)
	if _, ok := value.(float32); ok {
		// Read again as 64 bits, so that 0.1 stays 0.1.
		if f, err := strconv.ParseFloat(string(v), 64); err == nil {
			return f
		}
	}
	return value
}
