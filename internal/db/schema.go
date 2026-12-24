package db

import (
	"context"
	"io"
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

// schemaCache keeps the schema of each connection for a short time.
type schemaCache struct{}

func (*schemaCache) close() {}

func (postgresEngine) schemas(context.Context, io.Closer) ([]Schema, error) {
	return nil, errUnavailable
}

func (postgresEngine) rows(context.Context, io.Closer, Page) (Rows, error) {
	return Rows{}, errUnavailable
}

func (mysqlEngine) schemas(context.Context, io.Closer) ([]Schema, error) {
	return nil, errUnavailable
}

func (mysqlEngine) rows(context.Context, io.Closer, Page) (Rows, error) {
	return Rows{}, errUnavailable
}
