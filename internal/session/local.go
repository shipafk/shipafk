package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
)

// recentlyOver is how long a session that ended can still be named by the start of its name.
const recentlyOver = 14 * 24 * time.Hour

// Find returns the session of a member that ref names on the command line: a name, an id, or
// the start of one that fits a single session. Without ref it is the session whose worktree
// holds the folder dir, or the only one that runs.
func (s *Service) Find(ctx context.Context, memberID, ref, dir string) (Session, error) {
	all, err := s.listRows(ctx, "", nil)
	if err != nil {
		return Session{}, err
	}
	all = slices.DeleteFunc(all, func(v Session) bool { return v.MemberID != memberID || v.EndReason == EndReasonConfiguration })
	live := func(v Session) bool { return !over(v.State) }
	if ref == "" {
		if v, ok := within(all, dir); ok {
			return v, nil
		}
		running := slices.DeleteFunc(slices.Clone(all), func(v Session) bool { return !live(v) })
		switch len(running) {
		case 0:
			return Session{}, notFound("No session is running.")
		case 1:
			return running[0], nil
		}
		return Session{}, ambiguous("Several sessions are running. Name one of them", running)
	}
	recent := s.cfg.Clock.Now().Add(-recentlyOver)
	for _, fits := range []func(Session) bool{
		func(v Session) bool { return v.ID == ref || v.Name == ref && live(v) },
		func(v Session) bool { return v.Name == ref },
		func(v Session) bool {
			return (live(v) || v.EndedAt.After(recent)) &&
				(strings.HasPrefix(strings.ToLower(v.Name), strings.ToLower(ref)) || len(ref) >= 4 && strings.HasPrefix(v.ID, ref))
		},
	} {
		found := slices.DeleteFunc(slices.Clone(all), func(v Session) bool { return !fits(v) })
		if len(found) > 1 {
			// One that runs is meant rather than one that is over.
			if running := slices.DeleteFunc(slices.Clone(found), func(v Session) bool { return !live(v) }); len(running) > 0 {
				found = running
			}
		}
		switch len(found) {
		case 0:
		case 1:
			return found[0], nil
		default:
			return Session{}, ambiguous("Several sessions fit. Name one of them", found)
		}
	}
	return Session{}, notFound(fmt.Sprintf("There is no session called %q.", ref))
}

func notFound(message string) *rpc.Error {
	return &rpc.Error{Code: serverError, DataCode: "not_found", Message: message}
}

func ambiguous(message string, list []Session) *rpc.Error {
	names := make([]string, 0, len(list))
	for _, v := range list[:min(len(list), 10)] {
		names = append(names, fmt.Sprintf("%s (%s)", v.Name, v.ID[:8]))
	}
	return &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: message + ": " + strings.Join(names, ", ") + "."}
}

// within is the session whose worktree holds dir.
func within(list []Session, dir string) (Session, bool) {
	dir = realPath(dir)
	for _, v := range list {
		if v.Isolated && v.Workdir != "" && inFolder(realPath(v.Workdir), dir) {
			return v, true
		}
	}
	return Session{}, false
}

func realPath(p string) string {
	if p == "" {
		return ""
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

func inFolder(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	return root != "" && dir != "" && err == nil && (rel == "." || filepath.IsLocal(rel))
}

// ProjectAt returns the project whose main checkout, or one of whose worktrees, holds the
// folder dir: the innermost one. ok is false when there is none.
func (s *Service) ProjectAt(ctx context.Context, dir string) (id, slug string, ok bool, err error) {
	dir = realPath(dir)
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT p.id, p.slug, p.path FROM projects p WHERE p.archived_at IS NULL
		UNION ALL SELECT p.id, p.slug, s.workdir FROM sessions s JOIN projects p ON p.id = s.project_id
			WHERE p.archived_at IS NULL AND s.workdir <> '' AND s.isolated = 1`)
	if err != nil {
		return "", "", false, fmt.Errorf("session: read the projects: %w", err)
	}
	defer rows.Close()
	best := -1
	for rows.Next() {
		var i, sl, p string
		if err := rows.Scan(&i, &sl, &p); err != nil {
			return "", "", false, fmt.Errorf("session: read a project: %w", err)
		}
		if p = realPath(p); len(p) > best && inFolder(p, dir) {
			best, id, slug, ok = len(p), i, sl, true
		}
	}
	return id, slug, ok, rows.Err()
}

// AttachLocal attaches the command line of the owner to the terminal of a session's agent.
func (s *Service) AttachLocal(ctx context.Context, memberID, id string, cols, rows int) (*terminal.Attachment, error) {
	v, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if over(v.State) || v.TerminalID == "" {
		return nil, precondition("This session is not running. Start it again with \"resume\".")
	}
	return s.cfg.Terminals.Attach(ctx, terminal.Caller{MemberID: memberID, Role: rpc.RoleOwner}, v.TerminalID,
		terminal.AttachRequest{Cols: cols, Rows: rows, Replay: true})
}

// FromAgent says whether a process is one that an agent started. parent gives the parent of
// a process, or 0. An agent runs as the same user as its member, so without this it could
// answer its own questions with the command line.
func (s *Service) FromAgent(ctx context.Context, pid int, parent func(int) int) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT pid FROM terminals WHERE kind = ? AND state = 'running' AND pid IS NOT NULL`, string(terminal.KindAgent))
	if err != nil {
		return false, fmt.Errorf("session: read the agents: %w", err)
	}
	defer rows.Close()
	agents := map[int]bool{}
	for rows.Next() {
		var n sql.NullInt64
		if err := rows.Scan(&n); err != nil {
			return false, fmt.Errorf("session: read an agent: %w", err)
		}
		agents[int(n.Int64)] = n.Valid
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for range 64 {
		if pid <= 1 {
			return false, nil
		}
		if agents[pid] {
			return true, nil
		}
		pid = parent(pid)
	}
	return false, errors.New("session: the parents of a process have no end")
}

// PendingApproval is the approval a session waits for, as its event tells it.
func (s *Service) PendingApproval(ctx context.Context, id string) (approvalID, tool string, input []byte, err error) {
	var raw string
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT id, tool_name, tool_input FROM approvals WHERE session_id = ? AND state = 'pending'
		ORDER BY created_at, id LIMIT 1`, id).Scan(&approvalID, &tool, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil, precondition("This session does not wait for an answer.")
	}
	if err != nil {
		return "", "", nil, fmt.Errorf("session: read the pending approval: %w", err)
	}
	return approvalID, tool, []byte(raw), nil
}

// LastPrompts returns the numbers and texts of the newest prompts that are part of the
// conversation, the newest first.
func (s *Service) LastPrompts(ctx context.Context, id string, n int) (seqs []int64, texts []string, err error) {
	list, err := s.conversation(ctx, id, 0)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range slices.Backward(list) {
		if len(seqs) == n {
			break
		}
		seqs, texts = append(seqs, e.seq), append(texts, e.text)
	}
	return seqs, texts, nil
}
