package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

func init() { Register(Module{Name: "local", Order: OrderCtl - 1, Init: initLocal}) }

// The control commands of the session commands of the command line (F-41).
const (
	ctlLocalCall    = "local.call"
	ctlLocalSession = "local.session"
	ctlLocalProject = "local.project"
	ctlLocalPending = "local.pending"
	ctlLocalPrompts = "local.prompts"
	ctlLocalAttach  = "local.attach"
)

// localMethods are the methods the command line may call as the owner. None of them needs a
// proof, which only a device can give.
var localMethods = []string{
	"approval.decide", "git.changes", "git.changes.diff", "landing.cancel", "landing.enqueue", "landing.list", "project.create", "project.list",
	"session.configure", "session.end", "session.fork", "session.get", "session.interrupt", "session.list", "session.prompt",
	"session.resume", "session.rewind", "session.start",
}

// byAgentRefused says whether an agent must not make this call: it would answer for the
// member, or get a session that asks less than its own.
func byAgentRefused(method string, params json.RawMessage) bool {
	switch method {
	case "approval.decide", "session.configure":
		return true
	case "session.start":
		var p struct {
			PermissionMode *string `json:"permission_mode"`
		}
		return json.Unmarshal(params, &p) != nil || p.PermissionMode != nil && *p.PermissionMode == "auto"
	}
	return false
}

// localOwner is the owner of the server at its own command line (D-73).
type localOwner struct{ memberID string }

func (localOwner) Pairing() bool                { return false }
func (localOwner) Role() rpc.Role               { return rpc.RoleOwner }
func (localOwner) Revoked() bool                { return false }
func (o localOwner) MemberID() string           { return o.memberID }
func (localOwner) DeviceID() string             { return "" }
func (localOwner) HasProjectAccess(string) bool { return true }
func (localOwner) Local() bool                  { return true }

var _ rpc.Local = localOwner{}

func localError(code, message string) error { return &ctl.Error{Code: code, Message: message} }

// asCtl passes on what a service tells the member, and hides everything else.
func asCtl(err error) error {
	if told, ok := errors.AsType[*rpc.Error](err); ok {
		return localError(told.DataCode, told.Message)
	}
	return err
}

func initLocal(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	features, ok3 := Lookup[*feature.Set](d)
	sessions, ok4 := Lookup[*session.Service](d)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return errors.New("daemon: the local module needs the core and session modules")
	}
	l := &localCommands{db: db, router: router, sessions: sessions}
	on := func(h ctl.Handler) ctl.Handler {
		if features.On(feature.Sessions) {
			return h
		}
		return func(context.Context, json.RawMessage) (any, error) {
			return nil, localError("unavailable", "Sessions are turned off on this server. Add \"sessions\" to \"features\" in config.json.")
		}
	}
	return errors.Join(
		HandleCtl(d, ctlLocalCall, on(l.call)),
		HandleCtl(d, ctlLocalSession, on(l.session)),
		HandleCtl(d, ctlLocalProject, on(l.project)),
		HandleCtl(d, ctlLocalPending, on(l.pending)),
		HandleCtl(d, ctlLocalPrompts, on(l.prompts)),
		ctlServer(d).HandleStream(ctlLocalAttach, func(ctx context.Context, raw json.RawMessage) (any, func(*ctl.Stream), error) {
			if !features.On(feature.Sessions) {
				return nil, nil, localError("unavailable", "Sessions are turned off on this server.")
			}
			return l.attach(ctx, raw)
		}),
	)
}

type localCommands struct {
	db       *sql.DB
	router   *rpc.Router
	sessions *session.Service
}

func (l *localCommands) owner(ctx context.Context) (localOwner, error) {
	var id string
	err := l.db.QueryRowContext(ctx, `SELECT id FROM members WHERE role = 'owner' AND removed_at IS NULL`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return localOwner{}, localError("failed_precondition", "This server has no owner yet. Pair your phone or Mac first.")
	}
	return localOwner{id}, err
}

// call runs one method through the router, so that its schema, its role and its handler's own
// rules hold as they do for a device.
func (l *localCommands) call(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(raw, &p) != nil || !slices.Contains(localMethods, p.Method) {
		return nil, localError("invalid_argument", "This is not a command for the terminal.")
	}
	if byAgentRefused(p.Method, p.Params) {
		mine, err := l.sessions.FromAgent(ctx, ctl.PeerPID(ctx), ctl.ParentPID)
		if err != nil {
			return nil, err
		}
		if mine {
			return nil, localError("permission_denied", "An agent cannot do this. Answer from a device or from a terminal of your own.")
		}
	}
	owner, err := l.owner(ctx)
	if err != nil {
		return nil, err
	}
	message, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": p.Method, "params": p.Params})
	if err != nil {
		return nil, localError("invalid_argument", "The parameters are not valid.")
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
			Data    struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(l.router.Serve(ctx, owner, message), &answer); err != nil {
		return nil, fmt.Errorf("daemon: the answer to a local call: %w", err)
	}
	if answer.Error != nil {
		return nil, localError(answer.Error.Data.Code, answer.Error.Message)
	}
	return answer.Result, nil
}

type localRef struct {
	Session string `json:"session"`
	Dir     string `json:"dir"`
	N       int    `json:"n"`
	Cols    int    `json:"cols"`
	Rows    int    `json:"rows"`
}

func (l *localCommands) find(ctx context.Context, raw json.RawMessage) (localRef, localOwner, session.Session, error) {
	var p localRef
	if json.Unmarshal(raw, &p) != nil {
		return p, localOwner{}, session.Session{}, localError("invalid_argument", "The parameters are not valid.")
	}
	owner, err := l.owner(ctx)
	if err != nil {
		return p, owner, session.Session{}, err
	}
	v, err := l.sessions.Find(ctx, owner.memberID, p.Session, p.Dir)
	return p, owner, v, asCtl(err)
}

func (l *localCommands) session(ctx context.Context, raw json.RawMessage) (any, error) {
	_, _, v, err := l.find(ctx, raw)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": v.ID, "project_id": v.ProjectID, "name": v.Name, "state": string(v.State), "isolated": v.Isolated, "dir": v.Workdir}, nil
}

func (l *localCommands) project(ctx context.Context, raw json.RawMessage) (any, error) {
	var p localRef
	if json.Unmarshal(raw, &p) != nil {
		return nil, localError("invalid_argument", "The parameters are not valid.")
	}
	id, slug, ok, err := l.sessions.ProjectAt(ctx, p.Dir)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, localError("not_found", "This folder is not in a project.")
	}
	return map[string]string{"id": id, "slug": slug}, nil
}

func (l *localCommands) pending(ctx context.Context, raw json.RawMessage) (any, error) {
	_, _, v, err := l.find(ctx, raw)
	if err != nil {
		return nil, err
	}
	id, tool, input, err := l.sessions.PendingApproval(ctx, v.ID)
	if err != nil {
		return nil, asCtl(err)
	}
	return map[string]any{"approval_id": id, "session": v.Name, "tool": tool, "input": json.RawMessage(input)}, nil
}

func (l *localCommands) prompts(ctx context.Context, raw json.RawMessage) (any, error) {
	p, _, v, err := l.find(ctx, raw)
	if err != nil {
		return nil, err
	}
	seqs, texts, err := l.sessions.LastPrompts(ctx, v.ID, min(max(p.N, 1), 100))
	if err != nil {
		return nil, err
	}
	type prompt struct {
		Seq  int64  `json:"seq"`
		Text string `json:"text"`
	}
	list := []prompt{}
	for i := range seqs {
		list = append(list, prompt{seqs[i], texts[i]})
	}
	return map[string]any{"session_id": v.ID, "session": v.Name, "prompts": list}, nil
}

// attach connects a terminal on the server to the terminal of a session's agent.
func (l *localCommands) attach(ctx context.Context, raw json.RawMessage) (any, func(*ctl.Stream), error) {
	p, owner, v, err := l.find(ctx, raw)
	if err != nil {
		return nil, nil, err
	}
	if inside, err := l.sessions.FromAgent(ctx, ctl.PeerPID(ctx), ctl.ParentPID); err != nil {
		return nil, nil, err
	} else if inside {
		return nil, nil, localError("permission_denied", "An agent cannot attach to a session.")
	}
	a, err := l.sessions.AttachLocal(ctx, owner.memberID, v.ID, max(p.Cols, 1), max(p.Rows, 1))
	if err != nil {
		return nil, nil, asCtl(err)
	}
	return map[string]any{"name": v.Name, "read_only": a.ReadOnly}, func(s *ctl.Stream) {
		defer a.Close()
		go func() {
			// Ends when the client leaves or the daemon stops.
			defer a.Close()
			for {
				kind, b, err := s.Read()
				if err != nil {
					return
				}
				switch kind {
				case ctl.FrameData:
					if a.ReadOnly || a.Write(b) != nil {
						continue
					}
				case ctl.FrameResize:
					if cols, rows, ok := ctl.ParseSize(b); ok {
						_ = a.Resize(cols, rows)
					}
				}
			}
		}()
		if len(a.Replay) > 0 && s.Write(ctl.FrameData, a.Replay) != nil {
			return
		}
		// Taking the size of this terminal makes the agent draw everything again for it.
		_ = a.Write(nil)
		for b := range a.Output {
			if s.Write(ctl.FrameData, b) != nil {
				return
			}
		}
		_ = s.Write(ctl.FrameEnd, nil)
	}, nil
}
