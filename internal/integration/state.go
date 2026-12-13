package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/clock"
)

// ConnStatus is the stored status of an integration (SPEC 5.1 integration_state.status).
// An integration that was never connected, or was disconnected, is installed.
type ConnStatus string

const (
	StatusMissing   ConnStatus = "missing"
	StatusInstalled ConnStatus = "installed"
	StatusConnected ConnStatus = "connected"
	StatusError     ConnStatus = "error"
)

// Scope is the scope of one integration_state row.
type Scope string

const (
	ScopeServer Scope = "server"
	ScopeMember Scope = "member"
)

// State is one integration_state row.
type State struct {
	IntegrationID string
	Scope         Scope
	ScopeID       string
	InstalledVer  string // "" is NULL
	Status        ConnStatus
	Identity      string // "" is NULL
	Detail        string // "" is NULL
	CheckedAt     time.Time
}

// Store persists integration_state rows.
type Store struct {
	db  *sql.DB
	clk clock.Clock
}

// NewStore returns a Store on db; Set stamps CheckedAt from clk.
func NewStore(db *sql.DB, clk clock.Clock) *Store { return &Store{db: db, clk: clk} }

// Get returns the row for (integration, scope, scope id) and whether it exists.
func (s *Store) Get(ctx context.Context, integrationID string, scope Scope, scopeID string) (State, bool, error) {
	st := State{IntegrationID: integrationID, Scope: scope, ScopeID: scopeID}
	var ver, ident, detail sql.NullString
	var status string
	var ms int64
	err := s.db.QueryRowContext(ctx, `SELECT installed_ver, status, identity, detail, checked_at
		FROM integration_state WHERE integration_id = ? AND scope = ? AND scope_id = ?`,
		integrationID, string(scope), scopeID).Scan(&ver, &status, &ident, &detail, &ms)
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, fmt.Errorf("integration: reading state: %w", err)
	}
	st.InstalledVer, st.Status, st.Identity, st.Detail = ver.String, ConnStatus(status), ident.String, detail.String
	st.CheckedAt = time.UnixMilli(ms).UTC()
	return st, true, nil
}

// Set inserts or replaces the row and stamps CheckedAt with the clock; a status or scope
// outside the SPEC 5.1 values is an error and stores nothing. The detail is cut to DetailMax.
func (s *Store) Set(ctx context.Context, st State) error {
	_, err := s.put(ctx, st)
	return err
}

// put is Set that also returns the row as stored.
func (s *Store) put(ctx context.Context, st State) (State, error) {
	switch st.Status {
	case StatusMissing, StatusInstalled, StatusConnected, StatusError:
	default:
		return State{}, errors.New("integration: status is not one of missing, installed, connected, error")
	}
	if st.Scope != ScopeServer && st.Scope != ScopeMember {
		return State{}, errors.New("integration: scope is not server or member")
	}
	if st.IntegrationID == "" || st.ScopeID == "" {
		return State{}, errors.New("integration: a state row needs an integration id and a scope id")
	}
	st.Detail = capUTF8(st.Detail, DetailMax)
	st.CheckedAt = s.clk.Now().UTC().Truncate(time.Millisecond)
	_, err := s.db.ExecContext(ctx, `INSERT INTO integration_state
		(integration_id, scope, scope_id, installed_ver, status, identity, detail, checked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (integration_id, scope, scope_id) DO UPDATE SET
		installed_ver = excluded.installed_ver, status = excluded.status, identity = excluded.identity,
		detail = excluded.detail, checked_at = excluded.checked_at`,
		st.IntegrationID, string(st.Scope), st.ScopeID, nullable(st.InstalledVer), string(st.Status),
		nullable(st.Identity), nullable(st.Detail), st.CheckedAt.UnixMilli())
	if err != nil {
		return State{}, fmt.Errorf("integration: storing state: %w", err)
	}
	return st, nil
}

// List returns every row, ordered by integration, scope and scope id.
func (s *Store) List(ctx context.Context) ([]State, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT integration_id, scope, scope_id, installed_ver, status, identity, detail, checked_at
		FROM integration_state ORDER BY integration_id, scope, scope_id`)
	if err != nil {
		return nil, fmt.Errorf("integration: listing state: %w", err)
	}
	defer rows.Close()
	var out []State
	for rows.Next() {
		var st State
		var scope, status string
		var ver, ident, detail sql.NullString
		var ms int64
		if err := rows.Scan(&st.IntegrationID, &scope, &st.ScopeID, &ver, &status, &ident, &detail, &ms); err != nil {
			return nil, fmt.Errorf("integration: listing state: %w", err)
		}
		st.Scope, st.Status = Scope(scope), ConnStatus(status)
		st.InstalledVer, st.Identity, st.Detail = ver.String, ident.String, detail.String
		st.CheckedAt = time.UnixMilli(ms).UTC()
		out = append(out, st)
	}
	return out, rows.Err()
}

// ServerScopeID returns the scope id of the server scope: meta.server_id (SPEC 5.1). A
// database without one yields an error that wraps sql.ErrNoRows.
func (s *Store) ServerScopeID(ctx context.Context) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'server_id'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("integration: the database has no server id: %w", err)
	}
	if err != nil {
		return "", fmt.Errorf("integration: reading the server id: %w", err)
	}
	return v, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// capUTF8 cuts s to at most n bytes without splitting a character.
func capUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
