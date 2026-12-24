// Package audit writes the audit log: who did which sensitive operation on what. Actions
// are named noun.verb. A sensitive operation that cannot write its entry fails.
//
// The log is append only: no function of this package changes a stored row. This package
// deletes entries only in the retention work, once they are older than 365 days.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/shipafk/shipafk/internal/clock"
)

// The limits of one entry. An entry over a limit is refused, never cut.
const (
	maxTarget      = 512 // bytes
	maxDetailKeys  = 16
	maxDetailValue = 256 // bytes
)

var actionPattern = regexp.MustCompile(`^[a-z]+\.[a-z_]+$`)

// Errors name the field at fault and never quote it.
var (
	errNoAction    = errors.New("audit: action is empty")
	errBadAction   = errors.New("audit: action is not of the form noun.verb")
	errLongTarget  = errors.New("audit: target is longer than 512 bytes")
	errDetailKeys  = errors.New("audit: detail has more than 16 keys")
	errDetailValue = errors.New("audit: detail has a value longer than 256 bytes")
)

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

// execer is what an entry is inserted through: the database or a transaction on it.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Record stores e.
func (l *Log) Record(ctx context.Context, e Entry) error { return l.insert(ctx, l.db, e) }

// RecordTx stores e inside tx, a transaction on the log's database, so that the entry and
// the change it describes commit together. On an error the caller must not commit.
func (l *Log) RecordTx(ctx context.Context, tx *sql.Tx, e Entry) error { return l.insert(ctx, tx, e) }

func (l *Log) insert(ctx context.Context, to execer, e Entry) error {
	if err := check(e); err != nil {
		return err
	}
	detail := []byte("{}")
	if len(e.Detail) > 0 {
		var err error
		if detail, err = json.Marshal(e.Detail); err != nil {
			return fmt.Errorf("audit: detail: %w", err)
		}
	}
	if _, err := to.ExecContext(ctx, `INSERT INTO audit_log (ts, member_id, device_id, action, target, detail) VALUES (?, ?, ?, ?, ?, ?)`,
		l.clk.Now().UnixMilli(), nullable(e.MemberID), nullable(e.DeviceID), e.Action, nullable(e.Target), string(detail)); err != nil {
		return fmt.Errorf("audit: insert: %w", err)
	}
	return nil
}

func check(e Entry) error {
	switch {
	case e.Action == "":
		return errNoAction
	case !actionPattern.MatchString(e.Action):
		return errBadAction
	case len(e.Target) > maxTarget:
		return errLongTarget
	case len(e.Detail) > maxDetailKeys:
		return errDetailKeys
	}
	for _, v := range e.Detail {
		if len(v) > maxDetailValue {
			return errDetailValue
		}
	}
	return nil
}

// nullable stores an empty string as NULL.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
