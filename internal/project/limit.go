package project

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/rpc"
)

// LimitSource knows how many active projects the plan of a hosted server allows; false while
// there is no limit or it is not known.
type LimitSource interface {
	ProjectLimit() (limit int, known bool)
}

var (
	errActive     = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This project is not archived."}
	errFolderGone = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "The folder of this project is no longer on the server, or it is not a Git repository any more. The project stays archived."}
)

// Usage is the number of active projects of the whole server and how many its plan allows.
// limited is false when there is no limit or it is not known. A clone that is under way
// counts as active, because its row exists.
func (s *Service) Usage(ctx context.Context) (active, limit int, limited bool, err error) {
	if s.cfg.Limit == nil {
		return 0, 0, false, nil
	}
	if limit, limited = s.cfg.Limit(); !limited {
		return 0, 0, false, nil
	}
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT count(*) FROM projects WHERE archived_at IS NULL`).Scan(&active)
	return active, limit, true, err
}

// room refuses when the plan allows no further active project. Everything that adds or
// restores one asks it before it changes anything, and holds create until its row is
// written, so that two calls cannot both take the last place.
func (s *Service) room(ctx context.Context) error {
	active, limit, limited, err := s.Usage(ctx)
	if err != nil || !limited || active < limit {
		return err
	}
	allowed, used, archive := "1 active project", "1 is in use", "one"
	if limit != 1 {
		allowed = fmt.Sprintf("%d active projects", limit)
	}
	if active != 1 {
		used = fmt.Sprintf("%d are in use", active)
	}
	if n := active - limit + 1; n > 1 {
		archive = fmt.Sprint(n)
	}
	return &rpc.Error{Code: serverError, DataCode: "resource_exhausted",
		Message: fmt.Sprintf("Your plan allows %s, and %s. Archive %s to free a place.", allowed, used, archive)}
}

// restore takes archived_at away again, when the plan has room and the folder is still the
// repository it was. It never touches a file, and the sessions that ended stay ended.
func (s *Service) restore(ctx context.Context, req *rpc.Request) (any, error) {
	p, err := params(req)
	if err != nil {
		return nil, err
	}
	s.create.Lock()
	defer s.create.Unlock()
	pr, err := s.load(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	if pr.ArchivedAt == nil {
		return nil, errActive
	}
	var dir string
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, p.ProjectID).Scan(&dir); err != nil {
		return nil, err
	}
	if !s.isRepository(ctx, dir) {
		return nil, errFolderGone
	}
	if err := s.room(ctx); err != nil {
		return nil, err
	}
	if _, err := s.cfg.DB.ExecContext(ctx, `UPDATE projects SET archived_at = NULL WHERE id = ?`, p.ProjectID); err != nil {
		return nil, err
	}
	if pr, err = s.load(ctx, p.ProjectID); err != nil {
		return nil, err
	}
	s.log.Info("project restored", "project_id", p.ProjectID)
	return oneResult{pr}, nil
}

// isRepository reports whether dir, the stored path of a project, is still the top folder of
// a git working tree. A stored path has no link in it, so one that has become a link leads
// somewhere else and does not count.
func (s *Service) isRepository(ctx context.Context, dir string) bool {
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return false
	}
	top, err := s.cfg.Git.RevParse(ctx, dir, "--show-toplevel")
	if err != nil {
		return false
	}
	top, err = filepath.EvalSymlinks(filepath.FromSlash(top))
	return err == nil && top == dir
}
