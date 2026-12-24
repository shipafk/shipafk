// What the landing mode "pr" needs of the queue once its pull request is open: an entry in
// pr_open holds no slot, and whoever watches the pull requests ends it.
package landing

import (
	"context"
	"errors"
	"fmt"
)

// PullEntries returns the entries that wait for their pull request, by project.
func (s *Service) PullEntries(ctx context.Context) ([]Landing, error) {
	return s.query(ctx, `SELECT `+landingColumns+` FROM landings WHERE state = 'pr_open' ORDER BY project_id, created_at, id`)
}

// SetPRNumber stores the number of the pull request of the entry id.
func (s *Service) SetPRNumber(ctx context.Context, id string, number int) error {
	if number < 1 {
		return errors.New("landing: a pull request number is 1 or more")
	}
	res, err := s.cfg.DB.ExecContext(ctx, `UPDATE landings SET pr_number = ?, updated_at = ? WHERE id = ?`,
		number, s.cfg.Clock.Now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("landing: save the number of a pull request: %w", err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("landing: save the number of a pull request: %w", err)
	}
	if changed == 0 {
		return errNoLanding
	}
	return nil
}

// FinishPull moves an entry from pr_open to landed or cancelled. It returns conflict when the
// entry is not in pr_open.
func (s *Service) FinishPull(ctx context.Context, id, to string, detail Detail) error {
	if to != StateLanded && to != StateCancelled {
		return errors.New("landing: a pull request ends in landed or cancelled")
	}
	return s.move(ctx, id, StatePROpen, to, detail)
}
