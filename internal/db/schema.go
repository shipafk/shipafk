// The schema of a database and the pages of one table. Every read runs in a read-only
// transaction, also on a connection that is unlocked for writes. The only text of a request
// that reaches a database is a parameter: the names in a statement are the ones the catalog
// gave, quoted by the rules of the engine.

package db

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/shipafk/shipafk/internal/rpc"
)

// Schema is one schema of a database, as db.schema returns it.
type Schema struct {
	Name   string  `json:"name"`
	Tables []Table `json:"tables"`
}

// Table is one table of a schema.
type Table struct {
	Name    string   `json:"name"`
	Columns []Column `json:"columns"`
}

// Column is one column of a table.
type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
	PK   bool   `json:"pk"`
}

// Page asks for rows of one table.
type Page struct {
	Table         string
	Limit, Offset int
	OrderBy       *string
}

// Rows is one page of a table, as db.table.rows returns it.
type Rows struct {
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
	More    bool     `json:"more"`
}

const (
	maxSchemaTables = 2000
	maxPageLimit    = 500
	maxPageOffset   = 1_000_000
	schemaTTL       = 60 * time.Second
	gridTimeout     = 60 * time.Second
	// maxGridResult is one control frame (PROTOCOL 5) minus the JSON-RPC envelope around
	// the result.
	maxGridResult = 65514 - 256
	// maxGridInt is the largest integer that every JSON reader keeps exactly.
	maxGridInt = 1<<53 - 1
)

// gridCellSteps are the longest cells of a page, in bytes: the first with which the whole
// page fits one control frame is used.
var gridCellSteps = [...]int{4 << 10, 1 << 10, 256, 64}

var (
	errPageLimit    = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "A page has 1 to 500 rows."}
	errPageOffset   = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "A page can start at row 1,000,000 at the latest."}
	errOrderBy      = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Sort by one column of this table, with asc or desc."}
	errNoTable      = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This table does not exist."}
	errTwoTables    = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This name fits more than one table. Use a query to read it."}
	errPageTooLarge = &rpc.Error{Code: serverError, DataCode: "resource_exhausted", Message: "This page is too large to send. Ask for fewer rows."}
	// The driver's text is not passed on, because it can quote values of the table.
	errGridRead = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "The database could not read this."}
)

// schemaCache keeps the schema of each connection for a short time.
type schemaCache struct {
	mu      sync.Mutex
	entries map[string]schemaEntry
	writes  map[string]uint64 // how often each connection was cleared
}

type schemaEntry struct {
	at      time.Time
	schemas []Schema
}

// get returns the kept schema of a connection. seen is passed to put.
func (c *schemaCache) get(connectionID string, now time.Time) (schemas []Schema, seen uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[connectionID]
	if ok && now.Sub(e.at) < schemaTTL {
		return e.schemas, c.writes[connectionID], true
	}
	return nil, c.writes[connectionID], false
}

// put keeps a schema, unless the connection was cleared since get: a schema that was read
// while a write ran may be the old one.
func (c *schemaCache) put(connectionID string, seen uint64, now time.Time, schemas []Schema) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writes[connectionID] != seen {
		return
	}
	if c.entries == nil {
		c.entries = map[string]schemaEntry{}
	}
	c.entries[connectionID] = schemaEntry{at: now, schemas: schemas}
}

// clear forgets the schema of a connection. Every write on the connection calls it.
func (c *schemaCache) clear(connectionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writes == nil {
		c.writes = map[string]uint64{}
	}
	c.writes[connectionID]++
	delete(c.entries, connectionID)
}

func (c *schemaCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
}

// cachedSchema is db.schema for an opened connection: the kept schema, or a new read.
func (s *Service) cachedSchema(ctx context.Context, connectionID, engineName string, open io.Closer) ([]Schema, error) {
	schemas, seen, ok := s.schema.get(connectionID, s.cfg.Clock.Now())
	if ok {
		return schemas, nil
	}
	e, ok := s.engines[engineName]
	if !ok {
		return nil, errUnavailable
	}
	schemas, err := e.schemas(ctx, open)
	if err != nil {
		return nil, err
	}
	s.schema.put(connectionID, seen, s.cfg.Clock.Now(), schemas)
	return schemas, nil
}

// gridDialect is what differs between the engines.
type gridDialect struct {
	// tables selects the tables that are not the system's. one, when true, keeps only the
	// table whose "schema.table" is the parameter.
	tables func(one bool) string
	quote  func(schema, table string) string
	ident  func(name string) string
	limit  string // the LIMIT and OFFSET clause with its two parameters
}

// The primary key comes from pg_index: information_schema.table_constraints leaves out the
// tables on which the user may only select.
var postgresGrid = gridDialect{
	tables: func(one bool) string {
		filter := ""
		if one {
			filter = ` AND table_schema::text || '.' || table_name::text = $1`
		}
		return `WITH t AS (
SELECT table_schema, table_name FROM information_schema.tables
WHERE table_type IN ('BASE TABLE', 'FOREIGN') AND table_schema <> 'information_schema' AND left(table_schema, 3) <> 'pg_'` + filter + `
ORDER BY table_schema, table_name LIMIT ` + strconv.Itoa(maxSchemaTables) + `)
SELECT t.table_schema, t.table_name, c.column_name,
CASE c.data_type WHEN 'USER-DEFINED' THEN c.udt_name::text WHEN 'ARRAY' THEN substr(c.udt_name::text, 2) || '[]' ELSE c.data_type::text END,
EXISTS (SELECT 1 FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class r ON r.oid = i.indrelid
JOIN pg_catalog.pg_namespace n ON n.oid = r.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid = r.oid AND a.attnum = ANY(i.indkey)
WHERE i.indisprimary AND n.nspname = t.table_schema AND r.relname = t.table_name AND a.attname = c.column_name
AND array_position(i.indkey::int2[], a.attnum) < i.indnkeyatts)
FROM t LEFT JOIN information_schema.columns c ON c.table_schema = t.table_schema AND c.table_name = t.table_name
ORDER BY t.table_schema, t.table_name, c.ordinal_position`
	},
	quote: func(schema, table string) string { return pgx.Identifier{schema, table}.Sanitize() },
	ident: func(name string) string { return pgx.Identifier{name}.Sanitize() },
	limit: "LIMIT $1 OFFSET $2",
}

var mysqlGrid = gridDialect{
	tables: func(one bool) string {
		filter := ""
		if one {
			filter = ` AND CONCAT(table_schema, '.', table_name) = ?`
		}
		// A derived table and no WITH, which MySQL 5.7 does not have.
		return `SELECT t.table_schema, t.table_name, c.column_name, c.data_type,
EXISTS (SELECT 1 FROM information_schema.key_column_usage k
WHERE k.constraint_name = 'PRIMARY' AND k.table_schema = t.table_schema AND k.table_name = t.table_name AND k.column_name = c.column_name)
FROM (SELECT table_schema, table_name FROM information_schema.tables
WHERE table_type = 'BASE TABLE' AND LOWER(table_schema) NOT IN ('information_schema', 'mysql', 'performance_schema', 'sys')` + filter + `
ORDER BY table_schema, table_name LIMIT ` + strconv.Itoa(maxSchemaTables) + `) AS t
LEFT JOIN information_schema.columns c ON c.table_schema = t.table_schema AND c.table_name = t.table_name
ORDER BY t.table_schema, t.table_name, c.ordinal_position`
	},
	quote: func(schema, table string) string { return mysqlIdent(schema) + "." + mysqlIdent(table) },
	ident: mysqlIdent,
	limit: "LIMIT ? OFFSET ?",
}

// mysqlIdent quotes a name as MySQL reads it: between backticks, a backtick doubled.
func mysqlIdent(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

func (postgresEngine) schemas(ctx context.Context, open io.Closer) ([]Schema, error) {
	return postgresGrid.schemas(ctx, open)
}

func (postgresEngine) rows(ctx context.Context, open io.Closer, page Page) (Rows, error) {
	return postgresGrid.rows(ctx, open, page)
}

func (mysqlEngine) schemas(ctx context.Context, open io.Closer) ([]Schema, error) {
	return mysqlGrid.schemas(ctx, open)
}

func (mysqlEngine) rows(ctx context.Context, open io.Closer, page Page) (Rows, error) {
	return mysqlGrid.rows(ctx, open, page)
}

// gridBeginner is what these reads need of an opened database. *sql.DB and *sql.Conn are
// one, and so is a type that embeds either.
type gridBeginner interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

// gridReadOnly runs read in a read-only transaction and rolls it back.
func gridReadOnly(ctx context.Context, open io.Closer, read func(context.Context, *sql.Tx) error) error {
	b, ok := open.(gridBeginner)
	if !ok {
		return errUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, gridTimeout)
	defer cancel()
	tx, err := b.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return errGridRead
	}
	defer func() { _ = tx.Rollback() }() // nothing to keep
	return read(ctx, tx)
}

// gridCatalog reads the tables and columns a tables statement selects.
func gridCatalog(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]Schema, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errGridRead
	}
	defer rows.Close()
	out := []Schema{}
	for rows.Next() {
		var schema, table string
		var column, kind sql.NullString // null for a table without columns
		var pk bool
		if err := rows.Scan(&schema, &table, &column, &kind, &pk); err != nil {
			return nil, errGridRead
		}
		if len(out) == 0 || out[len(out)-1].Name != schema {
			out = append(out, Schema{Name: schema, Tables: []Table{}})
		}
		s := &out[len(out)-1]
		if len(s.Tables) == 0 || s.Tables[len(s.Tables)-1].Name != table {
			s.Tables = append(s.Tables, Table{Name: table, Columns: []Column{}})
		}
		if column.Valid {
			t := &s.Tables[len(s.Tables)-1]
			t.Columns = append(t.Columns, Column{Name: column.String, Type: kind.String, PK: pk})
		}
	}
	if rows.Err() != nil {
		return nil, errGridRead
	}
	return out, nil
}

func (d gridDialect) schemas(ctx context.Context, open io.Closer) ([]Schema, error) {
	var out []Schema
	err := gridReadOnly(ctx, open, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = gridCatalog(ctx, tx, d.tables(false))
		return err
	})
	if err != nil {
		return nil, err
	}
	return fitSchemas(out)
}

// fitSchemas cuts the list at the first table that would not fit one control frame. The
// result has no field that says so.
func fitSchemas(all []Schema) ([]Schema, error) {
	out := []Schema{}
	size := len(`{"schemas":[]}`)
	for _, s := range all {
		head, err := json.Marshal(Schema{Name: s.Name, Tables: []Table{}})
		if err != nil {
			return nil, fmt.Errorf("db: encoding a schema: %w", err)
		}
		size += len(head) + 1
		kept := Schema{Name: s.Name, Tables: []Table{}}
		for _, t := range s.Tables {
			b, err := json.Marshal(t)
			if err != nil {
				return nil, fmt.Errorf("db: encoding a table: %w", err)
			}
			if size += len(b) + 1; size > maxGridResult {
				if len(kept.Tables) > 0 {
					out = append(out, kept)
				}
				return out, nil
			}
			kept.Tables = append(kept.Tables, t)
		}
		out = append(out, kept)
	}
	return out, nil
}

// findTable returns the one table whose "schema.table" is name. The comparison is made
// here, because a catalog may compare names without their case.
func findTable(schemas []Schema, name string) (string, Table, error) {
	var schema string
	var table Table
	found := 0
	for _, s := range schemas {
		for _, t := range s.Tables {
			if s.Name+"."+t.Name == name {
				schema, table = s.Name, t
				found++
			}
		}
	}
	switch found {
	case 0:
		return "", Table{}, errNoTable
	case 1:
		return schema, table, nil
	}
	return "", Table{}, errTwoTables
}

// order builds the ORDER BY clause: the column asked for, then the primary key, so that
// rows with equal values keep their place from page to page. A table without a primary key
// has no such promise.
func (d gridDialect) order(t Table, orderBy *string) (string, error) {
	var terms []string
	sorted := ""
	if orderBy != nil {
		// The direction is the last word; a column name may hold spaces.
		i := strings.LastIndexByte(*orderBy, ' ')
		if i < 0 {
			return "", errOrderBy
		}
		name, direction := (*orderBy)[:i], (*orderBy)[i+1:]
		if direction != "asc" && direction != "desc" {
			return "", errOrderBy
		}
		at := slices.IndexFunc(t.Columns, func(c Column) bool { return c.Name == name })
		if at < 0 {
			return "", errOrderBy
		}
		sorted = t.Columns[at].Name
		terms = append(terms, d.ident(sorted)+" "+strings.ToUpper(direction))
	}
	for _, c := range t.Columns {
		if c.PK && (orderBy == nil || c.Name != sorted) {
			terms = append(terms, d.ident(c.Name)+" ASC")
		}
	}
	if len(terms) == 0 {
		return "", nil
	}
	return " ORDER BY " + strings.Join(terms, ", "), nil
}

func (d gridDialect) rows(ctx context.Context, open io.Closer, page Page) (Rows, error) {
	if page.Limit < 1 || page.Limit > maxPageLimit {
		return Rows{}, errPageLimit
	}
	if page.Offset < 0 || page.Offset > maxPageOffset {
		return Rows{}, errPageOffset
	}
	var out Rows
	err := gridReadOnly(ctx, open, func(ctx context.Context, tx *sql.Tx) error {
		schemas, err := gridCatalog(ctx, tx, d.tables(true), page.Table)
		if err != nil {
			return err
		}
		schema, table, err := findTable(schemas, page.Table)
		if err != nil {
			return err
		}
		order, err := d.order(table, page.OrderBy)
		if err != nil {
			return err
		}
		names := make([]string, len(table.Columns))
		quoted := make([]string, len(table.Columns))
		for i, c := range table.Columns {
			names[i], quoted[i] = c.Name, d.ident(c.Name)
		}
		query := "SELECT " + strings.Join(quoted, ", ") + " FROM " + d.quote(schema, table.Name) + order + " " + d.limit
		out, err = readPage(ctx, tx, names, page.Limit, query, page.Limit+1, page.Offset)
		return err
	})
	if err != nil {
		return Rows{}, err
	}
	return out, nil
}

// gridPage is a page with its cells cut to one length.
type gridPage struct {
	max  int // the longest cell, in bytes
	rows [][]any
	size int // of the encoded result
}

// readPage runs the statement of one page. It asks for one row more than limit, which only
// says that there are more.
//
// A page has every row asked for, never fewer because of its size: the next one starts
// limit rows later, so the rows left out would be missed. A page that does not fit one
// control frame has the long cells of all its rows cut, by the first of gridCellSteps with
// which it fits, and is refused when it fits with none.
func readPage(ctx context.Context, tx *sql.Tx, names []string, limit int, query string, args ...any) (Rows, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return Rows{}, errGridRead
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil || len(types) != len(names) {
		return Rows{}, errGridRead
	}
	out := Rows{Columns: names, Rows: [][]any{}}
	head, err := json.Marshal(out)
	if err != nil {
		return Rows{}, fmt.Errorf("db: encoding the columns: %w", err)
	}
	// The pages that still fit, the longest cells first. All are built in one pass, each from
	// the values of the driver.
	pages := make([]gridPage, len(gridCellSteps))
	for i, step := range gridCellSteps {
		pages[i] = gridPage{max: step, rows: [][]any{}, size: len(head)}
	}
	for read := 0; rows.Next(); read++ {
		if read == limit {
			out.More = true
			break
		}
		values := make([]any, len(names))
		into := make([]any, len(names))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			return Rows{}, errGridRead
		}
		fit := pages[:0]
		for _, p := range pages {
			line := make([]any, len(values))
			for i, v := range values {
				line[i] = gridCell(v, types[i].DatabaseTypeName(), p.max)
			}
			b, err := json.Marshal(line)
			if err != nil {
				return Rows{}, fmt.Errorf("db: encoding a row: %w", err)
			}
			if p.size += len(b) + 1; p.size > maxGridResult {
				continue
			}
			p.rows = append(p.rows, line)
			fit = append(fit, p)
		}
		clear(pages[len(fit):]) // lets the rows of a dropped page go
		if pages = fit; len(pages) == 0 {
			return Rows{}, errPageTooLarge
		}
	}
	if rows.Err() != nil {
		return Rows{}, errGridRead
	}
	out.Rows = pages[0].rows
	return out, nil
}

// gridCell turns a value of a driver into one that JSON holds exactly. A text or bytes over
// max bytes are cut; numbers, booleans, null and times never are.
func gridCell(v any, kind string, max int) any {
	kind = strings.ToUpper(kind)
	switch x := v.(type) {
	case nil, bool:
		return x
	case int64:
		if x > maxGridInt || x < -maxGridInt {
			return strconv.FormatInt(x, 10)
		}
		return x
	case uint64:
		if x > maxGridInt {
			return strconv.FormatUint(x, 10)
		}
		return x
	case float32:
		return gridCell(float64(x), kind, max)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64)
		}
		return x
	case string:
		if gridExactNumber(kind) {
			return x
		}
		return gridCut(x, max)
	case []byte:
		switch kind {
		case "BYTEA", "BINARY", "VARBINARY", "TINYBLOB", "BLOB", "MEDIUMBLOB", "LONGBLOB", "BIT", "GEOMETRY":
			return gridHex(x, max)
		}
		if !utf8.Valid(x) {
			return gridHex(x, max)
		}
		if gridExactNumber(kind) {
			return string(x)
		}
		return gridCut(string(x), max)
	case time.Time:
		switch kind {
		case "DATE":
			return x.Format(time.DateOnly)
		case "TIMESTAMP", "DATETIME":
			return x.Format("2006-01-02 15:04:05.999999999")
		}
		return x.Format(time.RFC3339Nano)
	}
	return gridCut(fmt.Sprint(v), max)
}

// gridExactNumber reports a column whose numbers a driver gives as text.
func gridExactNumber(kind string) bool {
	return kind == "NUMERIC" || kind == "DECIMAL"
}

// gridCut keeps at most max bytes of a text, whole characters, and marks a cut.
func gridCut(s string, max int) string {
	if len(s) <= max {
		return s
	}
	end := max
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}

// gridHex shows at most max/2 bytes as hex, with the length of them all.
func gridHex(b []byte, max int) string {
	shown, mark := b, ""
	if len(b) > max/2 {
		shown, mark = b[:max/2], "…"
	}
	return `\x` + hex.EncodeToString(shown) + mark + " (" + strconv.Itoa(len(b)) + " bytes)"
}
