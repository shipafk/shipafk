// The service.* methods. The router has already checked the role, the access to the project
// and the root. The proof of a protected action is the handler's, through
// action.Service.Check, which calls CheckProtected. No handler logs its params.
package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

var errNoCaller = &rpc.Error{Code: -32000, DataCode: "permission_denied", Message: "You do not have access to this."}

// Register registers the service.* methods on r, each behind the actions switch. The
// project_id and session_id resolvers are the ones the terminal module sets.
func (s *Service) Register(r *rpc.Router) {
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.sup.cfg.Features.Wrap(feature.Actions, h))
	}
	handle("service.list", s.handleList)
	handle("service.start", s.handleStart)
	handle("service.stop", s.handleStop)
	handle("service.restart", s.handleRestart)
}

// listed is a service as the protocol shows it.
type listed struct {
	ID         string  `json:"id"`
	ProjectID  string  `json:"project_id"`
	ActionID   string  `json:"action_id"`
	Root       string  `json:"root"`
	State      string  `json:"state"`
	Port       *int64  `json:"port"`
	Restarts   int     `json:"restarts"`
	TerminalID *string `json:"terminal_id"`
	StartedAt  *int64  `json:"started_at"`
	StoppedAt  *int64  `json:"stopped_at"`
}

type params struct {
	ProjectID string               `json:"project_id"`
	ActionID  string               `json:"action_id"`
	Root      string               `json:"root"`
	Confirm   *action.Confirmation `json:"confirm"`
}

// decode reads the params of req and returns the caller.
func decode(req *rpc.Request) (rpc.Caller, params, error) {
	var p params
	by, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, p, errNoCaller
	}
	// The router has validated the params. The error of Unmarshal may quote them.
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, p, errors.New("service: the params cannot be read")
	}
	return by, p, nil
}

func (s *Service) handleList(ctx context.Context, req *rpc.Request) (any, error) {
	_, p, err := decode(req)
	if err != nil {
		return nil, err
	}
	all, err := s.views(ctx, p.ProjectID, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"services": all}, nil
}

func (s *Service) handleStart(ctx context.Context, req *rpc.Request) (any, error) {
	return s.launch(ctx, req, s.Start)
}

func (s *Service) handleRestart(ctx context.Context, req *rpc.Request) (any, error) {
	return s.launch(ctx, req, s.Restart)
}

// launch serves service.start and service.restart, which differ only in what begin does.
func (s *Service) launch(ctx context.Context, req *rpc.Request,
	begin func(context.Context, rpc.Caller, action.Resolved, string, string) (Service, error),
) (any, error) {
	by, p, err := decode(req)
	if err != nil {
		return nil, err
	}
	actions := s.sup.cfg.Actions
	r, err := actions.Check(ctx, req, action.RunRequest{
		ProjectID: p.ProjectID, ActionID: p.ActionID, Root: p.Root, Kind: kindService, Confirm: p.Confirm,
	})
	if err != nil {
		return nil, err
	}
	// A protected service is in the audit log before it runs, or it does not run. Check has
	// made sure that a protected action was confirmed.
	if r.Protected {
		var commit string
		if p.Confirm != nil && p.Confirm.CommitSHA != nil {
			commit = *p.Confirm.CommitSHA
		}
		if err := actions.Record(ctx, req, r, p.ProjectID, map[string]string{"commit": commit}); err != nil {
			return nil, fmt.Errorf("service: write the audit entry: %w", err)
		}
	}
	v, err := begin(action.WithMember(ctx, by.MemberID()), by, r, p.ProjectID, p.Root)
	if err != nil {
		return nil, err
	}
	return s.answer(ctx, p.ProjectID, v.ID)
}

// handleStop needs the role that a start needs, and no proof.
func (s *Service) handleStop(ctx context.Context, req *rpc.Request) (any, error) {
	by, p, err := decode(req)
	if err != nil {
		return nil, err
	}
	ctx = action.WithMember(ctx, by.MemberID())
	r, err := s.sup.cfg.Actions.Resolve(ctx, p.ProjectID, p.ActionID)
	var e *rpc.Error
	switch {
	case errors.As(err, &e) && e.DataCode == "not_found":
		// The action left the project file while its service ran. Who could start it is
		// not known any more, so only an admin may stop it.
		r = action.Resolved{MinRole: rpc.RoleAdmin}
	case err != nil:
		return nil, err
	}
	if err := action.Protected(r, by.Role()); err != nil {
		return nil, err
	}
	v, err := s.Stop(ctx, by, p.ProjectID, p.ActionID, p.Root)
	if err != nil {
		return nil, err
	}
	return s.answer(ctx, p.ProjectID, v.ID)
}

// answer is the result of the methods that change one service.
func (s *Service) answer(ctx context.Context, projectID, serviceID string) (any, error) {
	all, err := s.views(ctx, projectID, serviceID)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, errNotFound
	}
	return map[string]any{"service": all[0]}, nil
}

// views returns the services of the project, or the one with serviceID when that is not
// empty. The root of a service is "main" for the main checkout, else the newest session that
// works in its folder. A service of a folder that no root names any more, because its
// worktree was removed, is left out: no request could reach it.
func (s *Service) views(ctx context.Context, projectID, serviceID string) ([]listed, error) {
	roots, err := s.roots(ctx, projectID)
	if err != nil {
		return nil, err
	}
	rows, err := s.sup.cfg.DB.QueryContext(ctx, `SELECT id, action_id, workdir, state, port, restarts, terminal_id,
		started_at, stopped_at FROM services WHERE project_id = ? AND (? = '' OR id = ?) ORDER BY action_id, workdir`,
		projectID, serviceID, serviceID)
	if err != nil {
		return nil, fmt.Errorf("service: list: %w", err)
	}
	defer rows.Close()
	out := []listed{}
	for rows.Next() {
		var (
			v                      = listed{ProjectID: projectID}
			workdir                string
			port, started, stopped sql.NullInt64
			terminalID             sql.NullString
		)
		if err := rows.Scan(&v.ID, &v.ActionID, &workdir, &v.State, &port, &v.Restarts, &terminalID,
			&started, &stopped); err != nil {
			return nil, fmt.Errorf("service: list: %w", err)
		}
		if v.Root = roots[workdir]; v.Root == "" {
			continue
		}
		if port.Valid && port.Int64 > 0 {
			v.Port = &port.Int64
		}
		if terminalID.String != "" {
			v.TerminalID = &terminalID.String
		}
		if started.Valid {
			v.StartedAt = &started.Int64
		}
		if stopped.Valid {
			v.StoppedAt = &stopped.Int64
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("service: list: %w", err)
	}
	return out, nil
}

// roots maps the folders of the project to the root that names each.
func (s *Service) roots(ctx context.Context, projectID string) (map[string]string, error) {
	main, err := s.sup.cfg.Git.Resolve(ctx, projectID, "main")
	if err != nil {
		return nil, err
	}
	rows, err := s.sup.cfg.DB.QueryContext(ctx,
		`SELECT workdir, id FROM sessions WHERE project_id = ? ORDER BY created_at, id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("service: list the sessions: %w", err)
	}
	defer rows.Close()
	roots := map[string]string{}
	for rows.Next() {
		var dir, id string
		if err := rows.Scan(&dir, &id); err != nil {
			return nil, fmt.Errorf("service: read a session: %w", err)
		}
		if dir != "" {
			roots[dir] = id
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("service: list the sessions: %w", err)
	}
	roots[main.Dir] = "main"
	return roots, nil
}
