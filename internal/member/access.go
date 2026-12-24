package member

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// Projects returns the ids of the projects the member may open, archived ones left out:
// every project for the owner and admins, else those the member was given.
func (s *Service) Projects(ctx context.Context, memberID string) ([]string, error) {
	var role string
	err := s.db.QueryRowContext(ctx, `SELECT role FROM members WHERE id = ? AND removed_at IS NULL`, memberID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoMember
	} else if err != nil {
		return nil, fmt.Errorf("member: read member: %w", err)
	}
	var rows *sql.Rows
	if role == "owner" || role == "admin" {
		rows, err = s.db.QueryContext(ctx, `SELECT id FROM projects WHERE archived_at IS NULL ORDER BY id`)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT p.id FROM project_access a JOIN projects p ON p.id = a.project_id
			WHERE a.member_id = ? AND p.archived_at IS NULL ORDER BY p.id`, memberID)
	}
	if err != nil {
		return nil, fmt.Errorf("member: list projects: %w", err)
	}
	return ids(rows)
}

// accessTx returns the project_access rows of a member, sorted.
func accessTx(ctx context.Context, tx *sql.Tx, memberID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT project_id FROM project_access WHERE member_id = ? ORDER BY project_id`, memberID)
	if err != nil {
		return nil, fmt.Errorf("member: read project access: %w", err)
	}
	return ids(rows)
}

// OnRemoved adds fn to the functions that run, in the order they were added, when a member
// is removed. fn ends what the member still has running. It may run again for the same
// member, and its context is never cancelled by the caller of the removal.
func (s *Service) OnRemoved(fn func(ctx context.Context, memberID string)) {
	s.removedMu.Lock()
	defer s.removedMu.Unlock()
	s.removed = append(s.removed, fn)
}

// runRemoved runs the OnRemoved functions.
func (s *Service) runRemoved(ctx context.Context, memberID string) {
	s.removedMu.Lock()
	fns := slices.Clone(s.removed)
	s.removedMu.Unlock()
	for _, fn := range fns {
		fn(ctx, memberID)
	}
}
