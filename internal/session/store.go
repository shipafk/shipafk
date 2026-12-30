// The session rows and the event log (SPEC 5.1). Append gives every stored event of a
// session the next number with no gap, and a mutex per session keeps the stored order and
// the sent order equal. A payload over maxEventPayload is cut in the row, and the whole
// field is written to a blob file before the row exists. Nothing here logs a payload or
// puts one in an error.
package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	maxEventPayload = 16 * 1024 // bytes of payload JSON in a row
	maxEventPage    = 200
	eventRetention  = 90 * 24 * time.Hour // after the session ended
)

var (
	errNoSession    = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This session does not exist."}
	errEventPayload = errors.New("session: an event payload is not valid JSON")
)

// sessionColumns is what scanSession reads, in its order.
const sessionColumns = `id, project_id, member_id, agent, name, state, workdir, isolated,
	COALESCE(branch, ''), COALESCE(base_branch, ''), COALESCE(base_commit, ''),
	COALESCE(permission_mode, ''), COALESCE(model, ''), COALESCE(terminal_id, ''),
	last_seq, created_at, updated_at, ended_at, COALESCE(end_reason, ''),
	COALESCE(effort, ''), COALESCE(forked_from, ''), COALESCE(next_settings, '')`

// EventRecord is one event of a session: the params of session.event and an item of
// session.events. Seq is 0 for an event that is sent and never stored.
type EventRecord struct {
	SessionID string          `json:"session_id"`
	Seq       int64           `json:"seq"`
	TS        int64           `json:"ts"` // Unix milliseconds
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
}

// storeState is what the rows and the event log keep in memory.
type storeState struct {
	eventMu sync.Mutex
	onEvent []func(ctx context.Context, s Session, seq int64, ev agent.Event)

	lockMu sync.Mutex
	locks  map[string]*eventLock
}

// eventLock orders the events of one session. It is dropped when nobody uses it.
type eventLock struct {
	sync.Mutex
	users int
}

// lockEvents takes the event lock of a session and returns the function that releases it.
func (s *Service) lockEvents(id string) func() {
	s.lockMu.Lock()
	if s.locks == nil {
		s.locks = map[string]*eventLock{}
	}
	l := s.locks[id]
	if l == nil {
		l = &eventLock{}
		s.locks[id] = l
	}
	l.users++
	s.lockMu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		s.lockMu.Lock()
		defer s.lockMu.Unlock()
		if l.users--; l.users == 0 {
			delete(s.locks, id)
		}
	}
}

func scanSession(row interface{ Scan(...any) error }) (Session, error) {
	var v Session
	var created, updated int64
	var ended sql.NullInt64
	err := row.Scan(&v.ID, &v.ProjectID, &v.MemberID, &v.Agent, &v.Name, &v.State, &v.Workdir, &v.Isolated,
		&v.Branch, &v.BaseBranch, &v.BaseCommit, &v.PermissionMode, &v.Model, &v.TerminalID,
		&v.LastSeq, &created, &updated, &ended, &v.EndReason, &v.Effort, &v.ForkedFrom, &v.NextSettings)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, errNoSession
	}
	if err != nil {
		return Session{}, fmt.Errorf("session: read a session: %w", err)
	}
	v.CreatedAt, v.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
	if ended.Valid {
		v.EndedAt = time.UnixMilli(ended.Int64)
	}
	return v, nil
}

// Get returns one session.
func (s *Service) Get(ctx context.Context, id string) (Session, error) {
	return scanSession(s.cfg.DB.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id = ?`, id))
}

// Active returns the sessions of a project that are not ended or failed; "" is every
// project.
func (s *Service) Active(ctx context.Context, projectID string) ([]Session, error) {
	return s.listRows(ctx, projectID, []State{StateStarting, StateWorking, StateAwaitingApproval, StateAwaitingInput, StateParked})
}

// listRows returns the sessions of a project ("" is every project) in one of states (none
// is every state), the last changed first.
func (s *Service) listRows(ctx context.Context, projectID string, states []State) ([]Session, error) {
	query := `SELECT ` + sessionColumns + ` FROM sessions WHERE (? = '' OR project_id = ?)`
	args := []any{projectID, projectID}
	if len(states) > 0 {
		query += ` AND state IN (?` + strings.Repeat(`, ?`, len(states)-1) + `)`
		for _, st := range states {
			args = append(args, string(st))
		}
	}
	rows, err := s.cfg.DB.QueryContext(ctx, query+` ORDER BY updated_at DESC, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("session: list sessions: %w", err)
	}
	defer rows.Close()
	list := []Session{}
	for rows.Next() {
		v, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session: list sessions: %w", err)
	}
	return list, nil
}

// freeName returns name, or name with the first suffix " 2", " 3" and so on that no other
// session of the project has.
func freeName(ctx context.Context, tx *sql.Tx, projectID, id, name string) (string, error) {
	free := name
	for n := 2; ; n++ {
		var used int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE project_id = ? AND name = ? AND id <> ?`,
			projectID, free, id).Scan(&used); err != nil {
			return "", fmt.Errorf("session: check a name: %w", err)
		}
		if used == 0 {
			return free, nil
		}
		free = name + " " + strconv.Itoa(n)
	}
}

// lockProject makes tx a writing transaction before it reads the names of a project, so
// that two calls never pick the same name.
func lockProject(ctx context.Context, tx *sql.Tx, projectID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET id = id WHERE id = ?`, projectID); err != nil {
		return fmt.Errorf("session: lock the project: %w", err)
	}
	return nil
}

// insertRow stores a new session and returns it as stored: with a name that is free in its
// project, no events, the current time and, when v names none, the state starting.
func (s *Service) insertRow(ctx context.Context, v Session) (Session, error) {
	if v.State == "" {
		v.State = StateStarting
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, fmt.Errorf("session: begin: %w", err)
	}
	defer tx.Rollback()
	if err := lockProject(ctx, tx, v.ProjectID); err != nil {
		return Session{}, err
	}
	name, err := freeName(ctx, tx, v.ProjectID, v.ID, v.Name)
	if err != nil {
		return Session{}, err
	}
	now := s.cfg.Clock.Now().UnixMilli()
	stored, err := scanSession(tx.QueryRowContext(ctx, `INSERT INTO sessions (id, project_id, member_id, agent, name, state,
			workdir, isolated, branch, base_branch, base_commit, permission_mode, model, terminal_id, effort, forked_from, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?)
		RETURNING `+sessionColumns,
		v.ID, v.ProjectID, v.MemberID, v.Agent, name, string(v.State), v.Workdir, v.Isolated,
		v.Branch, v.BaseBranch, v.BaseCommit, v.PermissionMode, v.Model, v.TerminalID, v.Effort, v.ForkedFrom, now, now))
	if err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("session: commit: %w", err)
	}
	return stored, nil
}

// setRowName renames a session, with the suffix of a new one when the name is taken.
func (s *Service) setRowName(ctx context.Context, id, name string) (Session, error) {
	old, err := s.Get(ctx, id)
	if err != nil {
		return Session{}, err
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, fmt.Errorf("session: begin: %w", err)
	}
	defer tx.Rollback()
	if err := lockProject(ctx, tx, old.ProjectID); err != nil {
		return Session{}, err
	}
	free, err := freeName(ctx, tx, old.ProjectID, id, name)
	if err != nil {
		return Session{}, err
	}
	v, err := scanSession(tx.QueryRowContext(ctx, `UPDATE sessions SET name = ?, updated_at = ? WHERE id = ? RETURNING `+sessionColumns,
		free, s.cfg.Clock.Now().UnixMilli(), id))
	if err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("session: commit: %w", err)
	}
	return v, nil
}

// setRowState writes a state. It checks no move and sends nothing: that is SetState's work.
func (s *Service) setRowState(ctx context.Context, id string, to State) (Session, error) {
	return scanSession(s.cfg.DB.QueryRowContext(ctx, `UPDATE sessions SET state = ?, updated_at = ? WHERE id = ? RETURNING `+sessionColumns,
		string(to), s.cfg.Clock.Now().UnixMilli(), id))
}

// setRowTerminal writes the terminal the session's agent runs in; "" is none.
func (s *Service) setRowTerminal(ctx context.Context, id, terminalID string) (Session, error) {
	return scanSession(s.cfg.DB.QueryRowContext(ctx, `UPDATE sessions SET terminal_id = NULLIF(?, ''), updated_at = ? WHERE id = ?
		RETURNING `+sessionColumns, terminalID, s.cfg.Clock.Now().UnixMilli(), id))
}

// endRow writes the end of a session: the state ended or failed, the reason and the time,
// which a second call keeps.
func (s *Service) endRow(ctx context.Context, id string, to State, reason string) (Session, error) {
	if to != StateEnded && to != StateFailed {
		return Session{}, fmt.Errorf("session: %q does not end a session", to)
	}
	now := s.cfg.Clock.Now().UnixMilli()
	return scanSession(s.cfg.DB.QueryRowContext(ctx, `UPDATE sessions SET state = ?, end_reason = NULLIF(?, ''),
		ended_at = COALESCE(ended_at, ?), updated_at = ? WHERE id = ? RETURNING `+sessionColumns,
		string(to), reason, now, now, id))
}

// Append stores an event under the session's next number and sends it, so that the stored
// order is the sent order.
func (s *Service) Append(ctx context.Context, id string, ev agent.Event) (int64, error) {
	if !json.Valid(ev.Payload) {
		return 0, errEventPayload
	}
	v, stored, err := s.appendLocked(ctx, id, ev)
	if err != nil {
		return 0, err
	}
	// The callbacks run outside the lock, so that one of them may append too.
	s.eventMu.Lock()
	callbacks := slices.Clone(s.onEvent)
	s.eventMu.Unlock()
	for _, fn := range callbacks {
		fn(context.WithoutCancel(ctx), v, v.LastSeq, stored)
	}
	return v.LastSeq, nil
}

// appendLocked stores and sends one event under the session's lock. It returns the session
// after the event and the event as stored.
func (s *Service) appendLocked(ctx context.Context, id string, ev agent.Event) (Session, agent.Event, error) {
	unlock := s.lockEvents(id)
	defer unlock()
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, agent.Event{}, fmt.Errorf("session: begin: %w", err)
	}
	defer tx.Rollback()
	now := s.cfg.Clock.Now().UnixMilli()
	// The first statement writes, so it takes the database write lock at once.
	v, err := scanSession(tx.QueryRowContext(ctx, `UPDATE sessions SET last_seq = last_seq + 1, updated_at = ? WHERE id = ?
		RETURNING `+sessionColumns, now, id))
	if err != nil {
		return Session{}, agent.Event{}, err
	}
	// The blob is on disk before the row that needs it.
	payload, err := s.cutDiffOf(id, v.LastSeq, ev)
	if err != nil {
		return Session{}, agent.Event{}, err
	}
	if payload, err = s.cutPayload(id, v.LastSeq, agent.Event{Kind: ev.Kind, Payload: payload}); err != nil {
		return Session{}, agent.Event{}, err
	}
	payload = fitFrame(payload)
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_events (session_id, seq, ts, kind, payload) VALUES (?, ?, ?, ?, ?)`,
		id, v.LastSeq, now, ev.Kind, string(payload)); err != nil {
		return Session{}, agent.Event{}, fmt.Errorf("session: insert an event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Session{}, agent.Event{}, fmt.Errorf("session: commit: %w", err)
	}
	s.notifyEvent(ctx, v.ProjectID, EventRecord{SessionID: id, Seq: v.LastSeq, TS: now, Kind: ev.Kind, Payload: payload})
	return v, agent.Event{Kind: ev.Kind, Payload: payload, Question: ev.Question}, nil
}

// Send sends an event that is never stored and has no number (assistant_delta).
func (s *Service) Send(ctx context.Context, id string, ev agent.Event) error {
	if !json.Valid(ev.Payload) {
		return errEventPayload
	}
	unlock := s.lockEvents(id)
	defer unlock()
	v, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	// Numbers start at 1, so 0 is no number; the schema requires the field.
	s.notifyEvent(ctx, v.ProjectID, EventRecord{SessionID: id, TS: s.cfg.Clock.Now().UnixMilli(), Kind: ev.Kind, Payload: ev.Payload})
	return nil
}

func (s *Service) notifyEvent(ctx context.Context, projectID string, e EventRecord) {
	// What is committed is sent, even when the caller has given up.
	s.cfg.Notifier.Notify(context.WithoutCancel(ctx), "session.event", e,
		rpc.Audience{Kind: rpc.AudienceProject, ProjectID: projectID})
}

// OnEvent adds a callback that runs after an event is committed. It must not block the
// caller of Append for more than one second.
func (s *Service) OnEvent(fn func(ctx context.Context, s Session, seq int64, ev agent.Event)) {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.onEvent = append(s.onEvent, fn)
}

// Events returns at most limit stored events, never more than maxEventPage, oldest first:
// the first ones after the number after, or, when before is above 0, the last ones before
// that number. A limit below 1 means maxEventPage.
func (s *Service) Events(ctx context.Context, id string, after, before int64, limit int) ([]EventRecord, error) {
	if limit < 1 || limit > maxEventPage {
		limit = maxEventPage
	}
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	query := `SELECT seq, ts, kind, payload FROM session_events WHERE session_id = ? AND seq > ?`
	args := []any{id, after}
	order := ` ORDER BY seq`
	if before > 0 {
		query += ` AND seq < ?`
		args = append(args, before)
		order = ` ORDER BY seq DESC`
	}
	rows, err := s.cfg.DB.QueryContext(ctx, query+order+` LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("session: read events: %w", err)
	}
	defer rows.Close()
	list := []EventRecord{}
	for rows.Next() {
		e := EventRecord{SessionID: id}
		var payload string
		if err := rows.Scan(&e.Seq, &e.TS, &e.Kind, &payload); err != nil {
			return nil, fmt.Errorf("session: read an event: %w", err)
		}
		e.Payload = json.RawMessage(payload)
		list = append(list, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session: read events: %w", err)
	}
	if before > 0 {
		slices.Reverse(list)
	}
	return list, nil
}

// Prune removes the events and the folder of every session that ended more than
// eventRetention before now. The session's row stays. A session that has not ended is
// never touched.
func (s *Service) Prune(ctx context.Context, now time.Time) error {
	ids, err := s.expiredSessions(ctx, now.Add(-eventRetention))
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, s.pruneSession(ctx, id))
	}
	return errors.Join(errs...)
}

func (s *Service) expiredSessions(ctx context.Context, cutoff time.Time) ([]string, error) {
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id FROM sessions
		WHERE state IN ('ended', 'failed') AND ended_at IS NOT NULL AND ended_at < ?`, cutoff.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("session: find ended sessions: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("session: find ended sessions: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session: find ended sessions: %w", err)
	}
	return ids, nil
}

// pruneSession removes the rows first, so that no row is ever left without its blob.
func (s *Service) pruneSession(ctx context.Context, id string) error {
	unlock := s.lockEvents(id)
	defer unlock()
	if _, err := s.cfg.DB.ExecContext(ctx, `DELETE FROM session_events WHERE session_id = ?`, id); err != nil {
		return fmt.Errorf("session: remove events: %w", err)
	}
	dir, err := s.sessionDir(id)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("session: remove the session folder: %w", err)
	}
	return nil
}

// sessionDir is <data>/sessions/<id>. It refuses an id that is not one folder name.
func (s *Service) sessionDir(id string) (string, error) {
	if s.cfg.DataDir == "" || id == "." || !filepath.IsLocal(id) || strings.ContainsAny(id, `/\`) {
		return "", errors.New("session: no folder for this session")
	}
	return filepath.Join(s.cfg.DataDir, "sessions", id), nil
}

// cutPayload returns the payload of ev as its row holds it. Only the input of a tool call
// or approval request and the output of a finished tool are ever cut, and only when the
// payload is over maxEventPayload. The whole field is written to the blob of seq before the
// cut payload is returned. A payload that cutting cannot bring under the limit, because of
// its other fields, is returned unchanged.
func (s *Service) cutPayload(id string, seq int64, ev agent.Event) (json.RawMessage, error) {
	var field string
	switch ev.Kind {
	case "tool_started", "approval_requested":
		field = "input"
	case "tool_finished":
		field = "output"
	}
	if field == "" || len(ev.Payload) <= maxEventPayload {
		return ev.Payload, nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(ev.Payload, &raw) != nil {
		return ev.Payload, nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw[field])))
	decoder.UseNumber() // numbers keep their text
	var value any
	if decoder.Decode(&value) != nil {
		return ev.Payload, nil
	}
	// The blob of input is its JSON as given; the blob of output is the text itself.
	var whole []byte
	var empty any
	switch v := value.(type) {
	case map[string]any:
		if field != "input" {
			return ev.Payload, nil
		}
		whole, empty = raw[field], map[string]any{}
	case string:
		if field != "output" {
			return ev.Payload, nil
		}
		whole, empty = []byte(v), ""
	default:
		return ev.Payload, nil
	}

	payload := map[string]any{}
	for k, v := range raw {
		payload[k] = v
	}
	encode := func(v any, cut bool) ([]byte, error) {
		payload[field] = v
		if cut {
			payload["truncated"] = true
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, errEventPayload
		}
		return b, nil
	}
	longest := longestString(value)
	b, err := encode(value, false)
	if err != nil || len(b) <= maxEventPayload {
		return b, err // only the spacing was too long
	}
	smallest, err := encode(empty, true)
	if err != nil {
		return nil, err
	}
	if len(smallest) > maxEventPayload {
		return ev.Payload, nil
	}
	if err := s.writeBlob(id, seq, field, whole); err != nil {
		return nil, err
	}
	// The longest strings are cut to one common length: the greatest that fits.
	best := smallest
	for low, high := 0, longest-1; low <= high; {
		mid := low + (high-low)/2
		b, err := encode(shortenStrings(value, mid), true)
		if err != nil {
			return nil, err
		}
		if len(b) <= maxEventPayload {
			best, low = b, mid+1
		} else {
			high = mid - 1
		}
	}
	return best, nil
}

// longestString is the length in bytes of the longest string value in v.
func longestString(v any) int {
	n := 0
	switch v := v.(type) {
	case string:
		n = len(v)
	case []any:
		for _, e := range v {
			n = max(n, longestString(e))
		}
	case map[string]any:
		for _, e := range v {
			n = max(n, longestString(e))
		}
	}
	return n
}

// shortenStrings returns a copy of v in which no string value is over n bytes. A string is
// cut on a character boundary.
func shortenStrings(v any, n int) any {
	switch v := v.(type) {
	case string:
		if len(v) <= n {
			return v
		}
		end := n
		for end > 0 && !utf8.RuneStart(v[end]) {
			end--
		}
		return v[:end]
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = shortenStrings(e, n)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = shortenStrings(e, n)
		}
		return out
	}
	return v
}

// writeBlob writes sessions/<id>/blobs/<seq>-<field> so that it is wholly there and durable
// when it returns: a temporary file, fsync, rename and fsync of the folders.
func (s *Service) writeBlob(id string, seq int64, field string, content []byte) (err error) {
	session, err := s.sessionDir(id)
	if err != nil {
		return err
	}
	dir := filepath.Join(session, "blobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("session: make the blob folder: %w", err)
	}
	f, err := os.CreateTemp(dir, ".*.tmp") // mode 0600
	if err != nil {
		return fmt.Errorf("session: create a blob: %w", err)
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if _, err := f.Write(content); err != nil {
		return fmt.Errorf("session: write a blob: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("session: sync a blob: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("session: close a blob: %w", err)
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, strconv.FormatInt(seq, 10)+"-"+field)); err != nil {
		return fmt.Errorf("session: name a blob: %w", err)
	}
	if runtime.GOOS == "windows" { // a folder cannot be synced there
		return nil
	}
	for _, d := range []string{dir, session, filepath.Dir(session), s.cfg.DataDir} {
		h, err := os.Open(d)
		if err != nil {
			return fmt.Errorf("session: open a blob folder: %w", err)
		}
		if err := errors.Join(h.Sync(), h.Close()); err != nil {
			return fmt.Errorf("session: sync a blob folder: %w", err)
		}
	}
	return nil
}
