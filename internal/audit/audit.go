// Package audit writes the audit log: who did which sensitive operation on what. Actions
// are named noun.verb. A sensitive operation that cannot write its entry fails.
package audit

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
)

var errNotBuilt = errors.New("audit: not built")

// Entry is one audit record. Detail holds names and counts, never a value.
type Entry struct {
	MemberID, DeviceID, Action, Target string
	Detail                             map[string]string
}

// Recorder writes audit entries.
type Recorder interface {
	// Record stores e. An error means nothing was recorded.
	Record(ctx context.Context, e Entry) error
}

// Log is the Recorder that keeps its entries in the database.
type Log struct {
	db  *sql.DB
	clk clock.Clock
}

var _ Recorder = (*Log)(nil)

// New returns the log on db, with entry times from clk.
func New(db *sql.DB, clk clock.Clock) *Log { return &Log{db: db, clk: clk} }

// Record stores e.
func (l *Log) Record(ctx context.Context, e Entry) error { return errNotBuilt }
