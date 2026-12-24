// The rows of the landings table. A waiting (queued) entry has a position, counted from 1 in
// its project; no other entry has one. Every change of state and of the positions it causes
// is one transaction, and is followed by landing.updated.
package landing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

var (
	errNoLanding   = &rpc.Error{Code: -32000, DataCode: "not_found", Message: "This landing does not exist."}
	errMoved       = &rpc.Error{Code: -32000, DataCode: "conflict", Message: "This landing has changed in the meantime."}
	errHasUnlanded = &rpc.Error{Code: -32000, DataCode: "conflict", Message: "This session already has a landing that is not finished."}
)

// storeState is what the rows need beyond the database.
type storeState struct{}

// Kept until the callers of these exist.
var _ = func(s *Service) []any {
	return []any{&s.storeState, s.insert, s.list, s.moveFirst}
}

// landingColumns is what scanLanding reads, in its order.
const landingColumns = `id, project_id, session_id, mode, state, COALESCE(position, 0),
	COALESCE(pr_number, 0), attempts, detail`

// busyStates are the states in which an entry holds its project's slot.
var busyStates = []string{StateRebasing, StateConflict, StateResolving, StateAwaitingReview, StateChecking, StatePushing}

// busyList is busyStates as SQL.
const busyList = `('rebasing', 'conflict', 'resolving', 'awaiting_review', 'checking', 'pushing')`

func busy(state string) bool { return slices.Contains(busyStates, state) }

func scanLanding(row interface{ Scan(...any) error }) (Landing, error) {
	var l Landing
	var detail string
	err := row.Scan(&l.ID, &l.ProjectID, &l.SessionID, &l.Mode, &l.State, &l.Position, &l.PRNumber, &l.Attempts, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		return Landing{}, errNoLanding
	}
	if err != nil {
		return Landing{}, fmt.Errorf("landing: read a landing: %w", err)
	}
	if err := json.Unmarshal([]byte(detail), &l.Detail); err != nil {
		return Landing{}, fmt.Errorf("landing: read the detail of a landing: %w", err)
	}
	return l, nil
}

// hasUnfinished reports whether the session has an entry, other than except, that has not
// landed and is not cancelled.
func hasUnfinished(ctx context.Context, tx *sql.Tx, sessionID, except string) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM landings
		WHERE session_id = ? AND id <> ? AND state NOT IN ('landed', 'cancelled')`, sessionID, except).Scan(&n); err != nil {
		return false, fmt.Errorf("landing: look for a session's landing: %w", err)
	}
	return n > 0, nil
}

// lastPosition is the position after every waiting entry of the project other than except.
func lastPosition(ctx context.Context, tx *sql.Tx, projectID, except string) (int, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), 0) + 1 FROM landings
		WHERE project_id = ? AND state = 'queued' AND id <> ?`, projectID, except).Scan(&n); err != nil {
		return 0, fmt.Errorf("landing: find the end of the queue: %w", err)
	}
	return n, nil
}

// servedDevice is the device of the request ctx serves, "" outside a served connection.
func servedDevice(ctx context.Context) string {
	p, ok := conn.PrincipalOf(ctx)
	if !ok {
		return ""
	}
	c, ok := p.(rpc.Caller)
	if !ok {
		return ""
	}
	return c.DeviceID()
}

// insert adds l at the end of its project's queue and returns it as stored. A session with an
// unfinished entry gets conflict. With the audit switch on, the detail column also keeps the
// device that asked, under "device": no part of Detail, so no client is sent it.
func (s *Service) insert(ctx context.Context, l Landing) (Landing, error) {
	if l.ID == "" {
		l.ID = s.cfg.IDs.ULID()
	}
	detail, err := json.Marshal(l.Detail)
	if err != nil {
		return Landing{}, fmt.Errorf("landing: encode a detail: %w", err)
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return Landing{}, fmt.Errorf("landing: begin: %w", err)
	}
	defer tx.Rollback()
	// The first statement writes, so that two calls never both find the session free.
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET id = id WHERE id = ?`, l.ProjectID); err != nil {
		return Landing{}, fmt.Errorf("landing: lock the project: %w", err)
	}
	taken, err := hasUnfinished(ctx, tx, l.SessionID, l.ID)
	if err != nil {
		return Landing{}, err
	}
	if taken {
		return Landing{}, errHasUnlanded
	}
	position, err := lastPosition(ctx, tx, l.ProjectID, l.ID)
	if err != nil {
		return Landing{}, err
	}
	now := s.cfg.Clock.Now().UnixMilli()
	var device any // NULL, which json_patch leaves out
	if d := servedDevice(ctx); d != "" && s.cfg.Features.On(feature.Audit) {
		device = d
	}
	stored, err := scanLanding(tx.QueryRowContext(ctx, `INSERT INTO landings
			(id, project_id, session_id, mode, state, position, attempts, detail, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'queued', ?, ?, json_patch(?, json_object('device', ?)), ?, ?)
		RETURNING `+landingColumns,
		l.ID, l.ProjectID, l.SessionID, l.Mode, position, l.Attempts, string(detail), device, now, now))
	if err != nil {
		return Landing{}, err
	}
	if err := tx.Commit(); err != nil {
		return Landing{}, fmt.Errorf("landing: commit: %w", err)
	}
	s.changed(ctx, stored)
	return stored, nil
}

// get returns one landing.
func (s *Service) get(ctx context.Context, id string) (Landing, error) {
	return scanLanding(s.cfg.DB.QueryRowContext(ctx, `SELECT `+landingColumns+` FROM landings WHERE id = ?`, id))
}

// list returns the landings of a project: the waiting ones by position, then the others, the
// newest first.
func (s *Service) list(ctx context.Context, projectID string) ([]Landing, error) {
	return s.query(ctx, `SELECT `+landingColumns+` FROM landings WHERE project_id = ?
		ORDER BY position IS NULL, position, created_at DESC, id DESC`, projectID)
}

func (s *Service) query(ctx context.Context, query string, args ...any) ([]Landing, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("landing: list landings: %w", err)
	}
	defer rows.Close()
	list := []Landing{}
	for rows.Next() {
		l, err := scanLanding(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("landing: list landings: %w", err)
	}
	return list, nil
}

// placement says how a change of state is made.
type placement struct {
	front      bool // an entry that goes back to queued becomes the first one
	onlyIfFree bool // only when no entry of the project holds the slot
}

// move takes a landing from the state from to the state to and stores detail. It returns
// conflict when the landing is not in from. An entry that goes back to queued from a state
// that holds the slot becomes the first one, and from any other state the last one. With from
// equal to to, only the detail changes.
//
// The saved commit is kept while the entry holds the slot: a detail without one keeps the
// stored one, and every other state drops it. The diff is kept only in awaiting_review.
func (s *Service) move(ctx context.Context, id, from, to string, detail Detail) error {
	return s.transition(ctx, id, from, to, detail, placement{front: busy(from)})
}

// moveFirst takes a landing that is in from back to the first place of the queue.
func (s *Service) moveFirst(ctx context.Context, id, from string, detail Detail) error {
	return s.transition(ctx, id, from, StateQueued, detail, placement{front: true})
}

func (s *Service) transition(ctx context.Context, id, from, to string, detail Detail, how placement) error {
	// A landed entry never leaves that state, so it lands once.
	if from == StateLanded {
		return errMoved
	}
	keep := busy(to) && detail.Commit == ""
	if !busy(to) {
		detail.Commit = ""
	}
	if to != StateAwaitingReview {
		detail.Diff, detail.DiffCut = "", false
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("landing: encode a detail: %w", err)
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("landing: begin: %w", err)
	}
	defer tx.Rollback()

	// The stored commit and device are read by the statement that replaces the detail. The
	// device stays in every state.
	update := `UPDATE landings SET state = ?,
		detail = json_patch(
			json_patch(?, CASE WHEN ? THEN json_object('commit', json_extract(detail, '$.commit')) ELSE '{}' END),
			json_object('device', json_extract(detail, '$.device'))),
		updated_at = ? WHERE id = ? AND state = ?`
	if how.onlyIfFree {
		update += ` AND NOT EXISTS (SELECT 1 FROM landings o WHERE o.project_id = landings.project_id
			AND o.state IN ` + busyList + `)`
	}
	// The first statement writes, so it takes the database write lock at once. The position
	// it returns is still the old one.
	l, err := scanLanding(tx.QueryRowContext(ctx, update+` RETURNING `+landingColumns,
		to, string(encoded), keep, s.cfg.Clock.Now().UnixMilli(), id, from))
	if errors.Is(err, errNoLanding) {
		if err := tx.Rollback(); err != nil {
			return fmt.Errorf("landing: roll back: %w", err)
		}
		if _, err := s.get(ctx, id); err != nil {
			return err
		}
		return errMoved
	}
	if err != nil {
		return err
	}

	switch {
	case from == StateQueued && to != StateQueued:
		if _, err := tx.ExecContext(ctx, `UPDATE landings SET position = NULL WHERE id = ?`, id); err != nil {
			return fmt.Errorf("landing: leave the queue: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE landings SET position = position - 1
			WHERE project_id = ? AND state = 'queued' AND position > ?`, l.ProjectID, l.Position); err != nil {
			return fmt.Errorf("landing: close the gap in the queue: %w", err)
		}
		l.Position = 0
	case from != StateQueued && to == StateQueued:
		// A cancelled entry comes back only when its session has no newer one.
		if from == StateCancelled {
			taken, err := hasUnfinished(ctx, tx, l.SessionID, id)
			if err != nil {
				return err
			}
			if taken {
				return errHasUnlanded
			}
		}
		position := 1
		if how.front {
			if _, err := tx.ExecContext(ctx, `UPDATE landings SET position = position + 1
				WHERE project_id = ? AND state = 'queued' AND id <> ?`, l.ProjectID, id); err != nil {
				return fmt.Errorf("landing: make room in the queue: %w", err)
			}
		} else if position, err = lastPosition(ctx, tx, l.ProjectID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE landings SET position = ? WHERE id = ?`, position, id); err != nil {
			return fmt.Errorf("landing: join the queue: %w", err)
		}
		l.Position = position
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("landing: commit: %w", err)
	}
	s.changed(ctx, l)
	if to == StateLanded {
		s.recordLanded(context.WithoutCancel(ctx), l)
	}
	return nil
}

// updated is the params of landing.updated.
type updated struct {
	LandingID string `json:"landing_id"`
	State     string `json:"state"`
	Detail    Detail `json:"detail"`
}

// changed tells the clients and the project's worker about a committed change.
func (s *Service) changed(ctx context.Context, l Landing) {
	// What is committed is sent, even when the caller has given up.
	s.cfg.Notifier.Notify(context.WithoutCancel(ctx), "landing.updated",
		updated{LandingID: l.ID, State: l.State, Detail: l.Detail},
		rpc.Audience{Kind: rpc.AudienceProject, ProjectID: l.ProjectID})
	s.wake(l.ProjectID)
}

// recordLanded records that l has landed and calls the OnLanded functions. Only the one change
// to landed calls it. The default branch has moved by now, so a failure here is only logged.
func (s *Service) recordLanded(ctx context.Context, l Landing) {
	if s.cfg.Audit != nil {
		var memberID, deviceID string
		err := s.cfg.DB.QueryRowContext(ctx, `SELECT s.member_id, COALESCE(json_extract(l.detail, '$.device'), '')
			FROM landings l JOIN sessions s ON s.id = l.session_id WHERE l.id = ?`, l.ID).Scan(&memberID, &deviceID)
		if !s.cfg.Features.On(feature.Audit) {
			deviceID = ""
		}
		if err == nil {
			err = s.cfg.Audit.Record(ctx, audit.Entry{
				MemberID: memberID, DeviceID: deviceID, Action: "landing.landed", Target: l.ID,
				Detail: map[string]string{"project_id": l.ProjectID, "session_id": l.SessionID},
			})
		}
		if err != nil {
			s.cfg.Logger.Error("a landing was not written to the audit log", "landing", l.ID, "error", err)
		}
	}
	for _, fn := range s.landedCallbacks() {
		fn(ctx, l)
	}
}

// next returns the first queued landing of a project, and false when there is none.
func (s *Service) next(ctx context.Context, projectID string) (Landing, bool, error) {
	l, err := scanLanding(s.cfg.DB.QueryRowContext(ctx, `SELECT `+landingColumns+` FROM landings
		WHERE project_id = ? AND state = 'queued' ORDER BY position, created_at, id LIMIT 1`, projectID))
	if errors.Is(err, errNoLanding) {
		return Landing{}, false, nil
	}
	if err != nil {
		return Landing{}, false, err
	}
	return l, true, nil
}
