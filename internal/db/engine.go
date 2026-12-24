package db

import (
	"context"
	"io"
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

type postgresEngine struct{}

type mysqlEngine struct{}

// poolSet holds the open pools of the connections.
type poolSet struct{}

func (*poolSet) close() {}

func (postgresEngine) open(context.Context, Conn, bool) (io.Closer, error) {
	return nil, errUnavailable
}

func (postgresEngine) query(context.Context, io.Closer, string, string) (Result, error) {
	return Result{}, errUnavailable
}

func (postgresEngine) cancel(context.Context, io.Closer, string) error { return errUnavailable }

func (mysqlEngine) open(context.Context, Conn, bool) (io.Closer, error) {
	return nil, errUnavailable
}

func (mysqlEngine) query(context.Context, io.Closer, string, string) (Result, error) {
	return Result{}, errUnavailable
}

func (mysqlEngine) cancel(context.Context, io.Closer, string) error { return errUnavailable }
