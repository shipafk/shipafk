// Package project serves project.* (F-10): list, get, update and archive, and create from
// an adopted folder or as an empty repository. Every git call goes through the hardened
// runner of internal/git; an adopted tree is only read, never written.
package project

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

const serverError = -32000

// landingPR is the landing mode that opens pull requests.
const landingPR = "pr"

var (
	errDenied   = &rpc.Error{Code: serverError, DataCode: "permission_denied", Message: "You do not have access to this."}
	errNotFound = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This project does not exist."}
	errArchived = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This project is archived."}
	errNotBuilt = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This is not available on this server yet."}
)

func invalid(reason string) error {
	return &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: reason}
}

// Config configures the projects service.
type Config struct {
	DB            *sql.DB
	Git           *git.Runner
	Clock         clock.Clock
	IDs           *id.Generator
	Logger        *slog.Logger
	WorkspaceRoot string // cloned and empty projects live at <WorkspaceRoot>/<slug>
	Hosted        bool   // config.json hosted
	Home          string // os.UserHomeDir in the daemon

	// Identity returns the name and email of a member's commits, for the first commit of an
	// empty project. Without it, or when it fails, that commit carries the server's own name.
	Identity func(ctx context.Context, memberID string) (name, email string, err error)
}

// Service serves project.*.
type Service struct {
	cfg Config
	log *slog.Logger

	create sync.Mutex // one create at a time, so a slug and its folder are claimed once

	mu        sync.Mutex
	onArchive []func(ctx context.Context, projectID string)
}

// New returns the projects service.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Git == nil || cfg.Clock == nil || cfg.IDs == nil {
		return nil, errors.New("project: DB, Git, Clock and IDs are required")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{cfg: cfg, log: log}, nil
}

// Register registers the project.* methods and the project_id scope resolver on r. The
// resolver accepts any project row, archived ones included, so access is decided by
// rpc.ProjectAccess and the archived state by the handlers.
func (s *Service) Register(r *rpc.Router) {
	r.SetResolver("project_id", s.Resolve)
	r.Register("project.list", s.list, rpc.ListFilter)
	r.Register("project.get", s.get)
	r.Register("project.create", s.createProject)
	r.Register("project.update", s.update)
	r.Register("project.archive", s.archive)
	r.Register("project.restore", s.restore)
}

// Resolve is the project_id scope resolver: the id must name a projects row.
func (s *Service) Resolve(ctx context.Context, id string) (rpc.Target, error) {
	var one int
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, id).Scan(&one)
	return rpc.Target{ProjectID: id}, err
}

// OnArchive adds fn to the callbacks run after a project is archived (M4 ends its sessions).
func (s *Service) OnArchive(fn func(ctx context.Context, projectID string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onArchive = append(s.onArchive, fn)
}

// project is the schema's project object; the server path is never sent.
type project struct {
	ID             string  `json:"id"`
	Slug           string  `json:"slug"`
	Name           string  `json:"name"`
	DefaultBranch  string  `json:"default_branch"`
	Landing        string  `json:"landing"`
	SessionsActive int     `json:"sessions_active"`
	Adopted        bool    `json:"adopted"`
	RemoteURL      *string `json:"remote_url"`
	CreatedAt      int64   `json:"created_at"`
	ArchivedAt     *int64  `json:"archived_at"`
}

type oneResult struct {
	Project project `json:"project"`
}

// selectProject reads project rows; a session is active until it has ended or failed.
const selectProject = `SELECT p.id, p.slug, p.name, p.default_branch, p.landing, p.adopted, p.remote_url,
	p.created_at, p.archived_at,
	(SELECT count(*) FROM sessions s WHERE s.project_id = p.id AND s.state NOT IN ('ended', 'failed'))
	FROM projects p`

type scanner interface{ Scan(dest ...any) error }

func scanProject(sc scanner) (project, error) {
	var p project
	err := sc.Scan(&p.ID, &p.Slug, &p.Name, &p.DefaultBranch, &p.Landing, &p.Adopted, &p.RemoteURL,
		&p.CreatedAt, &p.ArchivedAt, &p.SessionsActive)
	return p, err
}

func (s *Service) load(ctx context.Context, id string) (project, error) {
	p, err := scanProject(s.cfg.DB.QueryRowContext(ctx, selectProject+` WHERE p.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return project{}, errNotFound
	}
	return p, err
}

// list answers every project to Owner and Admin and, to Member and Viewer, only those with
// a project_access row. Archived projects are listed with their archived_at; the app's
// default list shows the rows whose archived_at is null.
func (s *Service) list(ctx context.Context, req *rpc.Request) (any, error) {
	c, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errDenied
	}
	q, args := selectProject, []any(nil)
	if c.Role() < rpc.RoleAdmin {
		q += ` JOIN project_access a ON a.project_id = p.id AND a.member_id = ?`
		args = append(args, c.MemberID())
	}
	rows, err := s.cfg.DB.QueryContext(ctx, q+` ORDER BY p.created_at, p.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return struct {
		Projects []project `json:"projects"`
	}{out}, nil
}

type idParams struct {
	ProjectID string `json:"project_id"`
	Landing   string `json:"landing"`
}

func params(req *rpc.Request) (idParams, error) {
	var p idParams
	if err := json.Unmarshal(req.Params, &p); err != nil || p.ProjectID == "" {
		return p, invalid("The parameters are not valid for this method.")
	}
	return p, nil
}

func (s *Service) get(ctx context.Context, req *rpc.Request) (any, error) {
	p, err := params(req)
	if err != nil {
		return nil, err
	}
	pr, err := s.load(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	return oneResult{pr}, nil
}

// update sets projects.landing, the only settable field (the schema refuses any other).
func (s *Service) update(ctx context.Context, req *rpc.Request) (any, error) {
	p, err := params(req)
	if err != nil {
		return nil, err
	}
	res, err := s.cfg.DB.ExecContext(ctx, `UPDATE projects SET landing = ? WHERE id = ? AND archived_at IS NULL`,
		p.Landing, p.ProjectID)
	if err != nil {
		return nil, err
	}
	if p.Landing == landingPR {
		// The repository may have come to GitHub, or moved there, since the project was added.
		if err := s.recordOrigin(ctx, p.ProjectID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if err := s.changed(ctx, res, p.ProjectID); err != nil {
		return nil, err
	}
	pr, err := s.load(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	return oneResult{pr}, nil
}

// archive sets archived_at and runs the archive callbacks. It never touches a file.
func (s *Service) archive(ctx context.Context, req *rpc.Request) (any, error) {
	p, err := params(req)
	if err != nil {
		return nil, err
	}
	res, err := s.cfg.DB.ExecContext(ctx, `UPDATE projects SET archived_at = ? WHERE id = ? AND archived_at IS NULL`,
		s.cfg.Clock.Now().UnixMilli(), p.ProjectID)
	if err != nil {
		return nil, err
	}
	if err := s.changed(ctx, res, p.ProjectID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	hooks := append([]func(context.Context, string){}, s.onArchive...)
	s.mu.Unlock()
	for _, fn := range hooks {
		fn(ctx, p.ProjectID)
	}
	pr, err := s.load(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	return oneResult{pr}, nil
}

// restore will take archived_at away again. Until it is built it refuses and changes nothing.
func (s *Service) restore(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

// changed maps an UPDATE guarded by archived_at IS NULL that changed no row to not_found or
// failed_precondition (archived).
func (s *Service) changed(ctx context.Context, res sql.Result, id string) error {
	n, err := res.RowsAffected()
	if err != nil || n == 1 {
		return err
	}
	if _, err := s.load(ctx, id); err != nil {
		return err
	}
	return errArchived
}
