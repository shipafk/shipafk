package db

// F-26, the schema browser and the table grid. The driver is a fake: it answers the catalog
// statements from a list, and runs the statement of a page on SQLite in memory, which reads
// both "double quotes" and `backticks`. So a name that is quoted wrongly gives an error or
// wrong values, and the order of the rows is a real one.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
)

type m26s7Column struct {
	schema, table, column, kind string
	pk                          bool
}

type m26s7Fake struct {
	real *sql.DB

	mu       sync.Mutex
	columns  []m26s7Column // in catalog order
	queries  []string
	readOnly []bool // one for each transaction
}

func (f *m26s7Fake) Connect(context.Context) (driver.Conn, error) { return &m26s7Conn{f}, nil }
func (f *m26s7Fake) Driver() driver.Driver                        { return nil }

// pages returns the statements that read rows of a table.
func (f *m26s7Fake) pages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, q := range f.queries {
		if !strings.Contains(q, "information_schema") {
			out = append(out, q)
		}
	}
	return out
}

func (f *m26s7Fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

type m26s7Conn struct{ f *m26s7Fake }

func (*m26s7Conn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (*m26s7Conn) Close() error                        { return nil }
func (*m26s7Conn) Begin() (driver.Tx, error)           { return nil, errors.New("not used") }
func (*m26s7Conn) Commit() error                       { return nil }
func (*m26s7Conn) Rollback() error                     { return nil }

func (c *m26s7Conn) BeginTx(_ context.Context, o driver.TxOptions) (driver.Tx, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.readOnly = append(c.f.readOnly, o.ReadOnly)
	return c, nil
}

func (c *m26s7Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	f := c.f
	f.mu.Lock()
	f.queries = append(f.queries, query)
	columns := slices.Clone(f.columns)
	f.mu.Unlock()

	if strings.Contains(query, "information_schema") {
		out := &m26s7Rows{names: []string{"table_schema", "table_name", "column_name", "data_type", "pk"}}
		for _, col := range columns {
			if len(args) == 1 && !strings.EqualFold(col.schema+"."+col.table, args[0].Value.(string)) {
				continue
			}
			out.data = append(out.data, []driver.Value{col.schema, col.table, col.column, col.kind, col.pk})
		}
		return out, nil
	}

	values := make([]any, len(args))
	for i, a := range args {
		values[i] = a.Value
	}
	rows, err := f.real.QueryContext(ctx, strings.Replace(query, "LIMIT $1 OFFSET $2", "LIMIT ? OFFSET ?", 1), values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := &m26s7Rows{names: names}
	for rows.Next() {
		row := make([]any, len(names))
		into := make([]any, len(names))
		for i := range row {
			into[i] = &row[i]
		}
		if err := rows.Scan(into...); err != nil {
			return nil, err
		}
		line := make([]driver.Value, len(row))
		for i, v := range row {
			line[i] = v
		}
		out.data = append(out.data, line)
	}
	return out, rows.Err()
}

type m26s7Rows struct {
	names []string
	data  [][]driver.Value
}

func (r *m26s7Rows) Columns() []string { return r.names }
func (r *m26s7Rows) Close() error      { return nil }

func (r *m26s7Rows) Next(dest []driver.Value) error {
	if len(r.data) == 0 {
		return io.EOF
	}
	copy(dest, r.data[0])
	r.data = r.data[1:]
	return nil
}

func m26s7Open(t *testing.T) (*m26s7Fake, *sql.DB) {
	t.Helper()
	real, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	real.SetMaxOpenConns(1) // every attached database belongs to one connection
	f := &m26s7Fake{real: real}
	open := sql.OpenDB(f)
	t.Cleanup(func() {
		_ = open.Close()
		_ = real.Close()
	})
	return f, open
}

// table creates a table on SQLite and lists it in the fake catalog.
func (f *m26s7Fake) table(t *testing.T, schema, table string, columns []string, pk string, rows ...[]any) {
	t.Helper()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.real.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var attached int
	if err := f.real.QueryRow(`SELECT count(*) FROM pragma_database_list WHERE name = ?`, schema).Scan(&attached); err != nil {
		t.Fatal(err)
	}
	if attached == 0 {
		exec("ATTACH ':memory:' AS " + mysqlIdent(schema))
	}
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = mysqlIdent(c)
		f.columns = append(f.columns, m26s7Column{schema, table, c, "text", c == pk})
	}
	name := mysqlIdent(schema) + "." + mysqlIdent(table)
	exec("CREATE TABLE " + name + " (" + strings.Join(quoted, ", ") + ")")
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(columns)), ", ")
	for _, row := range rows {
		exec("INSERT INTO "+name+" VALUES ("+marks+")", row...)
	}
}

func m26s7Service(clk clock.Clock) *Service {
	return &Service{
		cfg:     Config{Clock: clk},
		engines: map[string]engine{enginePostgres: postgresEngine{}, engineMySQL: mysqlEngine{}},
	}
}

func m26s7Code(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.DataCode
	}
	return ""
}

var m26s7Engines = map[string]engine{enginePostgres: postgresEngine{}, engineMySQL: mysqlEngine{}}

func TestF26_grid_quoting(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{postgresGrid.quote("Sales Data", `or"der`), `"Sales Data"."or""der"`},
		{postgresGrid.ident("select"), `"select"`},
		{postgresGrid.ident("a`b"), "\"a`b\""},
		{mysqlGrid.quote("Sales Data", "or`der"), "`Sales Data`.`or``der`"},
		{mysqlGrid.ident("select"), "`select`"},
		{mysqlGrid.ident(`a"b`), "`a\"b`"},
	} {
		if c.got != c.want {
			t.Errorf("quoted %q, want %q", c.got, c.want)
		}
	}
}

func TestF26_grid_oddNamesInBothEngines(t *testing.T) {
	schema, table := `My "Shop"`, "Order `Items\" select"
	columns := []string{"id", "select", "First Name", `a"b`, "a`b", "from"}
	for name, e := range m26s7Engines {
		t.Run(name, func(t *testing.T) {
			f, open := m26s7Open(t)
			f.table(t, schema, table, columns, "id", []any{1, "s", "n", "q", "k", "f"})
			schemas, err := e.schemas(context.Background(), open)
			if err != nil {
				t.Fatal(err)
			}
			if len(schemas) != 1 || schemas[0].Name != schema || len(schemas[0].Tables) != 1 ||
				schemas[0].Tables[0].Name != table || len(schemas[0].Tables[0].Columns) != len(columns) {
				t.Fatalf("schema: %+v", schemas)
			}
			for _, column := range columns {
				order := column + " desc"
				got, err := e.rows(context.Background(), open, Page{Table: schema + "." + table, Limit: 10, OrderBy: &order})
				if err != nil {
					t.Fatalf("order by %q: %v", column, err)
				}
				if !slices.Equal(got.Columns, columns) || got.More {
					t.Fatalf("columns %q, more %v", got.Columns, got.More)
				}
				b, _ := json.Marshal(got.Rows)
				if string(b) != `[[1,"s","n","q","k","f"]]` {
					t.Fatalf("rows %s", b)
				}
			}
			for _, readOnly := range f.readOnly {
				if !readOnly {
					t.Fatal("a transaction was not read-only")
				}
			}
			if len(f.readOnly) != 1+len(columns) {
				t.Fatalf("%d transactions", len(f.readOnly))
			}
		})
	}
}

func TestF26_grid_orderByIsAColumnAndADirection(t *testing.T) {
	for name, e := range m26s7Engines {
		t.Run(name, func(t *testing.T) {
			f, open := m26s7Open(t)
			f.table(t, "app", "x", []string{"id", "n"}, "id", []any{1, 2})
			for _, order := range []string{
				"", " asc", "id", "id ", "id up", "id ASC", "id  asc", "nope asc", "ID asc", "1 asc",
				"id; drop table x", "id; drop table x asc", "id asc; drop table x", "id desc --",
				"id asc, n desc", "id,n asc", "(select 1) asc", "id asc nulls first",
			} {
				_, err := e.rows(context.Background(), open, Page{Table: "app.x", Limit: 10, OrderBy: &order})
				if m26s7Code(err) != "invalid_argument" {
					t.Errorf("order_by %q: %v", order, err)
				}
			}
			if got := f.pages(); len(got) != 0 {
				t.Fatalf("statements reached the table: %q", got)
			}
		})
	}
}

func TestF26_grid_pagesOfEqualValuesHaveEveryRowOnce(t *testing.T) {
	var rows [][]any
	for i := range 23 {
		id := (i*7)%23 + 1 // stored out of order
		rows = append(rows, []any{id, id % 2})
	}
	for name, e := range m26s7Engines {
		for _, order := range []string{"g asc", "g desc", ""} {
			t.Run(name+" "+order, func(t *testing.T) {
				f, open := m26s7Open(t)
				f.table(t, "app", "t", []string{"id", "g"}, "id", rows...)
				var orderBy *string
				if order != "" {
					orderBy = &order
				}
				seen := map[int64]int{}
				for offset := 0; ; offset += 5 {
					got, err := e.rows(context.Background(), open, Page{Table: "app.t", Limit: 5, Offset: offset, OrderBy: orderBy})
					if err != nil {
						t.Fatal(err)
					}
					for _, row := range got.Rows {
						seen[row[0].(int64)]++
					}
					if got.More != (offset+5 < len(rows)) {
						t.Fatalf("offset %d: more %v", offset, got.More)
					}
					if !got.More {
						break
					}
				}
				if len(seen) != len(rows) {
					t.Fatalf("%d rows seen, want %d", len(seen), len(rows))
				}
				for id, n := range seen {
					if n != 1 {
						t.Errorf("row %d seen %d times", id, n)
					}
				}
				d := postgresGrid
				if name == engineMySQL {
					d = mysqlGrid
				}
				want := " ORDER BY " + d.ident("id") + " ASC "
				if order != "" {
					want = " ORDER BY " + d.ident("g") + " " + strings.ToUpper(strings.Fields(order)[1]) + ", " + d.ident("id") + " ASC "
				}
				if q := f.pages()[0]; !strings.Contains(q, want) {
					t.Errorf("statement %q lacks %q", q, want)
				}
			})
		}
	}
}

// Without a primary key a page has no promise of a stable order.
func TestF26_grid_withoutAPrimaryKey(t *testing.T) {
	table := Table{Name: "t", Columns: []Column{{Name: "g"}, {Name: "h"}}}
	order := "g asc"
	if got, err := postgresGrid.order(table, &order); err != nil || got != ` ORDER BY "g" ASC` {
		t.Errorf("sorted: %q, %v", got, err)
	}
	if got, err := postgresGrid.order(table, nil); err != nil || got != "" {
		t.Errorf("unsorted: %q, %v", got, err)
	}
}

func TestF26_grid_primaryKeyColumnsFollowTheSortColumn(t *testing.T) {
	table := Table{Name: "t", Columns: []Column{{Name: "a", PK: true}, {Name: "b", PK: true}, {Name: "g"}}}
	order := "b desc"
	if got, err := mysqlGrid.order(table, &order); err != nil || got != " ORDER BY `b` DESC, `a` ASC" {
		t.Errorf("order: %q, %v", got, err)
	}
}

func TestF26_grid_refusedPages(t *testing.T) {
	f, open := m26s7Open(t)
	f.table(t, "app", "t", []string{"id"}, "id")
	f.table(t, "a.b", "c", []string{"id"}, "id")
	f.table(t, "a", "b.c", []string{"id"}, "id")
	for _, c := range []struct {
		page Page
		code string
	}{
		{Page{Table: "app.t", Limit: 0}, "invalid_argument"},
		{Page{Table: "app.t", Limit: 501}, "invalid_argument"},
		{Page{Table: "app.t", Limit: 1, Offset: -1}, "invalid_argument"},
		{Page{Table: "app.t", Limit: 1, Offset: 1_000_001}, "invalid_argument"},
		{Page{Table: "app.gone", Limit: 1}, "not_found"},
		{Page{Table: "App.T", Limit: 1}, "not_found"},
		{Page{Table: "t", Limit: 1}, "not_found"},
		{Page{Table: "app.t; drop table app.t", Limit: 1}, "not_found"},
		{Page{Table: "a.b.c", Limit: 1}, "invalid_argument"},
	} {
		if _, err := (postgresEngine{}).rows(context.Background(), open, c.page); m26s7Code(err) != c.code {
			t.Errorf("%+v: %v, want %s", c.page, err, c.code)
		}
	}
	if got := f.pages(); len(got) != 0 {
		t.Fatalf("statements reached a table: %q", got)
	}
	got, err := (postgresEngine{}).rows(context.Background(), open, Page{Table: "app.t", Limit: 500, Offset: 1_000_000})
	if err != nil || got.More || got.Rows == nil || len(got.Rows) != 0 {
		t.Fatalf("the last offset: %+v, %v", got, err)
	}
}

func TestF26_grid_aHandleWithoutTransactionsIsRefused(t *testing.T) {
	_, err := (postgresEngine{}).schemas(context.Background(), io.NopCloser(strings.NewReader("")))
	if m26s7Code(err) != "unavailable" {
		t.Fatalf("got %v", err)
	}
}

func TestF26_grid_values(t *testing.T) {
	f, open := m26s7Open(t)
	long := strings.Repeat("é", gridCellSteps[0])
	f.table(t, "app", "t", []string{"id", "big", "text", "bytes", "none"}, "id",
		[]any{1, int64(9223372036854775807), long, []byte{0xff, 0x00}, nil})
	got, err := (postgresEngine{}).rows(context.Background(), open, Page{Table: "app.t", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	row := got.Rows[0]
	if row[1] != "9223372036854775807" {
		t.Errorf("a 64-bit number lost its digits: %v", row[1])
	}
	if s := row[2].(string); len(s) != gridCellSteps[0]+len("…") || !strings.HasSuffix(s, "é…") {
		t.Errorf("a long text was not cut at a character: %d bytes", len(s))
	}
	if row[3] != `\xff00 (2 bytes)` {
		t.Errorf("bytes: %v", row[3])
	}
	if row[4] != nil {
		t.Errorf("null: %v", row[4])
	}
}

// m26s7Wide is a table of 30 columns whose cells have width bytes. The first is the key.
func m26s7Wide(t *testing.T, f *m26s7Fake, width, count int) {
	t.Helper()
	columns := make([]string, 30)
	for i := range columns {
		columns[i] = "c" + strconv.Itoa(i)
	}
	var rows [][]any
	for i := range count {
		row := make([]any, len(columns))
		for j := range row {
			row[j] = fmt.Sprintf("%0*d", width, i)
		}
		rows = append(rows, row)
	}
	f.table(t, "app", "t", columns, "c0", rows...)
}

// m26s7Size is the length of a page as it is sent.
func m26s7Size(t *testing.T, page Rows) int {
	t.Helper()
	b, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

func TestF26_grid_aPageThatFitsIsUnchanged(t *testing.T) {
	f, open := m26s7Open(t)
	text, raw := strings.Repeat("x", 4<<10), []byte(strings.Repeat("\xff", 2<<10))
	f.table(t, "app", "t", []string{"id", "text", "raw"}, "id", []any{1, text, raw})
	got, err := (postgresEngine{}).rows(context.Background(), open, Page{Table: "app.t", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got.Rows[0][1] != text || got.Rows[0][2] != `\x`+strings.Repeat("ff", 2<<10)+" (2048 bytes)" {
		t.Fatal("a value that fits was changed")
	}
}

func TestF26_grid_longCellsAreCutToFitOneFrame(t *testing.T) {
	// The 1024th byte of the text is inside a character.
	text, raw := "a"+strings.Repeat("é", 1500), []byte(strings.Repeat("\xff", 3000))
	var rows [][]any
	for i := range 30 {
		rows = append(rows, []any{i, text, raw})
	}
	for name, e := range m26s7Engines {
		t.Run(name, func(t *testing.T) {
			f, open := m26s7Open(t)
			f.table(t, "app", "t", []string{"id", "text", "raw"}, "id", rows...)
			var ids []int64
			for _, c := range []struct {
				offset, rows int
				more         bool
			}{{0, 20, true}, {20, 10, false}} {
				got, err := e.rows(context.Background(), open, Page{Table: "app.t", Limit: 20, Offset: c.offset})
				if err != nil {
					t.Fatal(err)
				}
				if len(got.Rows) != c.rows || got.More != c.more {
					t.Fatalf("offset %d: %d rows, more %v", c.offset, len(got.Rows), got.More)
				}
				if size := m26s7Size(t, got); size > maxGridResult {
					t.Fatalf("offset %d: %d bytes", c.offset, size)
				}
				for _, row := range got.Rows {
					ids = append(ids, row[0].(int64))
					if c.offset != 0 {
						continue
					}
					// 4 KiB does not fit for 20 rows, and 1 KiB is the next step.
					if s := row[1].(string); s != "a"+strings.Repeat("é", 511)+"…" || !utf8.ValidString(s) {
						t.Fatalf("text of %d bytes", len(s))
					}
					if row[2] != `\x`+strings.Repeat("ff", 512)+"… (3000 bytes)" {
						t.Fatalf("bytes of %d characters", len(row[2].(string)))
					}
				}
			}
			for i, id := range ids {
				if id != int64(i) {
					t.Fatalf("rows %v", ids)
				}
			}
			if len(ids) != len(rows) {
				t.Fatalf("%d rows", len(ids))
			}
		})
	}
}

// Cells shorter than the last step cannot be cut, so only a smaller limit helps.
func TestF26_grid_manyShortCellsNeedASmallerLimit(t *testing.T) {
	f, open := m26s7Open(t)
	m26s7Wide(t, f, 20, 100)
	_, err := (postgresEngine{}).rows(context.Background(), open, Page{Table: "app.t", Limit: 100})
	if m26s7Code(err) != "resource_exhausted" {
		t.Fatalf("got %v", err)
	}
	got, err := (postgresEngine{}).rows(context.Background(), open, Page{Table: "app.t", Limit: 50})
	if err != nil || len(got.Rows) != 50 || !got.More {
		t.Fatalf("a smaller page: %d rows, %v", len(got.Rows), err)
	}
}

func TestF26_grid_numbersAreNeverCut(t *testing.T) {
	digits := strings.Repeat("9", 100)
	for _, kind := range []string{"NUMERIC", "DECIMAL"} {
		if gridCell(digits, kind, 64) != digits || gridCell([]byte(digits), kind, 64) != digits {
			t.Errorf("%s was cut", kind)
		}
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	if got := gridCell(at, "TIMESTAMPTZ", 4); got != at.Format(time.RFC3339Nano) {
		t.Errorf("a time was cut: %v", got)
	}
}

func TestF26_grid_aPageOverOneFrameIsRefused(t *testing.T) {
	f, open := m26s7Open(t)
	m26s7Wide(t, f, 100, 40) // over one frame also with cells of 64 bytes
	_, err := (postgresEngine{}).rows(context.Background(), open, Page{Table: "app.t", Limit: 40})
	if m26s7Code(err) != "resource_exhausted" {
		t.Fatalf("got %v", err)
	}
	got, err := (postgresEngine{}).rows(context.Background(), open, Page{Table: "app.t", Limit: 10})
	if err != nil || len(got.Rows) != 10 || !got.More {
		t.Fatalf("a smaller page: %d rows, %v", len(got.Rows), err)
	}
}

func TestF26_schema_atMost2000TablesAndOneFrame(t *testing.T) {
	for name, d := range map[string]gridDialect{enginePostgres: postgresGrid, engineMySQL: mysqlGrid} {
		if !strings.Contains(d.tables(false), "LIMIT "+strconv.Itoa(2000)) {
			t.Errorf("%s: the catalog statement has no limit of 2000 tables", name)
		}
	}
	s := Schema{Name: "app", Tables: []Table{}}
	for i := range 2000 {
		s.Tables = append(s.Tables, Table{Name: "table_" + strconv.Itoa(i), Columns: []Column{{Name: "id", Type: "uuid", PK: true}}})
	}
	got, err := fitSchemas([]Schema{s})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(struct {
		Schemas []Schema `json:"schemas"`
	}{got})
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxGridResult || len(got) != 1 || len(got[0].Tables) == 0 || len(got[0].Tables) >= 2000 {
		t.Fatalf("%d bytes, %d schemas", len(b), len(got))
	}
}

func TestF26_schema_keptFor60SecondsUntilAWrite(t *testing.T) {
	f, open := m26s7Open(t)
	f.table(t, "app", "t", []string{"id"}, "id")
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	s := m26s7Service(clk)
	read := func(connection string, want int) {
		t.Helper()
		if _, err := s.cachedSchema(context.Background(), connection, enginePostgres, open); err != nil {
			t.Fatal(err)
		}
		if got := f.count(); got != want {
			t.Fatalf("%d catalog reads, want %d", got, want)
		}
	}
	read("one", 1)
	clk.Advance(59 * time.Second)
	read("one", 1)
	read("two", 2)
	clk.Advance(time.Second)
	read("one", 3)
	s.schema.clear("one")
	read("one", 4)
	read("two", 4)

	// A schema read while a write ran is not kept.
	_, seen, _ := s.schema.get("three", clk.Now())
	s.schema.clear("three")
	s.schema.put("three", seen, clk.Now(), []Schema{})
	if _, _, ok := s.schema.get("three", clk.Now()); ok {
		t.Fatal("an old schema was kept")
	}

	s.schema.close()
	read("one", 5)
}
