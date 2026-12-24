package agentconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"path/filepath"
	"slices"
	"sync"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/rpc"
)

// maxAnswer is the largest result of agent.config.read: a response is one frame, and the
// rest of the frame is the JSON-RPC envelope.
const maxAnswer = 65400

var (
	errUnknownAgent = &rpc.Error{Code: serverError, DataCode: "agent_missing", Message: "This server does not have this agent."}
	errManaged      = &rpc.Error{Code: serverError, DataCode: "permission_denied",
		Message: "Your organisation manages this file. It can only be read."}
	errUnsendable = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This file is too large to open here."}
)

// hooksMu keeps the content a save of a member's settings replaces and the save together, so
// that the audit entry of a change of hooks is decided on what was really replaced.
var hooksMu sync.Mutex

// Register adds the agent.config.* methods to r, behind the agent-config switch. The router
// refuses a viewer; the access to a project is checked here, because the methods have the
// server scope.
func (s *Service) Register(r *rpc.Router) {
	r.Register("agent.config.list", s.cfg.Features.Wrap(feature.AgentConfig, s.list))
	r.Register("agent.config.read", s.cfg.Features.Wrap(feature.AgentConfig, s.read))
	r.Register("agent.config.write", s.cfg.Features.Wrap(feature.AgentConfig, s.write))
	r.Register("agent.config.delete", s.cfg.Features.Wrap(feature.AgentConfig, s.remove))
}

type configParams struct {
	Agent     string      `json:"agent"`
	Scope     agent.Scope `json:"scope"`
	ProjectID string      `json:"project_id"`
	ID        string      `json:"id"`
	Content   string      `json:"content"`
	IfMatch   *string     `json:"if_match"`
}

// call is one request whose caller may use the scope it names.
type call struct {
	params configParams
	target Target
	device string
	store  store
}

// global reports whether the call is about the caller's own configuration.
func (c call) global() bool { return c.params.Scope == agent.ScopeGlobal }

// begin reads a request. The member of the global scope is always the caller: no param
// names another one.
func (s *Service) begin(req *rpc.Request) (call, error) {
	var c call
	if err := json.Unmarshal(req.Params, &c.params); err != nil {
		return call{}, fmt.Errorf("agentconfig: read the params: %w", err)
	}
	caller, ok := req.Principal.(rpc.Caller)
	if !ok {
		return call{}, errGlobalDenied
	}
	c.device = caller.DeviceID()
	c.target.MemberID = caller.MemberID()
	switch c.params.Scope {
	case agent.ScopeGlobal:
		c.store = s.global
	case agent.ScopeProject:
		if err := rpc.ProjectAccess(req.Principal, c.params.ProjectID); err != nil {
			return call{}, err
		}
		if s.cfg.DB == nil || s.cfg.Env == nil || s.cfg.Git == nil {
			return call{}, errNotBuilt
		}
		c.store, c.target.ProjectID = s.project, c.params.ProjectID
	default:
		return call{}, errInvalidID
	}
	if c.target.Agent, ok = s.cfg.Agents(c.params.Agent); !ok {
		return call{}, errUnknownAgent
	}
	return c, nil
}

// file reads the id of the call. The organisation's file is in the global scope only, and a
// member's own configuration has no MCP file.
func (c call) file() (ID, error) {
	file, err := ParseID(c.params.ID)
	if err != nil {
		return ID{}, err
	}
	if c.global() && file.Kind == KindMCP || !c.global() && file.Kind == KindManaged {
		return ID{}, errInvalidID
	}
	return file, nil
}

type listResult struct {
	Files []File `json:"files"`
}

type readResult struct {
	Content string `json:"content"`
	Etag    string `json:"etag"`
}

type deleteResult struct {
	LandingID *string `json:"landing_id"`
}

func (s *Service) list(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := s.begin(req)
	if err != nil {
		return nil, err
	}
	files, err := c.store.list(ctx, c.target)
	if err != nil {
		return nil, err
	}
	if c.global() {
		managed, ok, err := s.managedFile(ctx, c.target)
		if err != nil {
			return nil, err
		}
		if ok {
			files = append(files, File{ID: string(KindManaged), Path: filepath.ToSlash(managed), Exists: true})
		}
	}
	return listResult{Files: files}, nil
}

func (s *Service) read(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := s.begin(req)
	if err != nil {
		return nil, err
	}
	file, err := c.file()
	if err != nil {
		return nil, err
	}
	var res readResult
	if file.Kind == KindManaged {
		res, err = s.readManaged(ctx, c.target)
	} else {
		res.Content, res.Etag, err = c.store.read(ctx, c.target, file)
	}
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		return nil, fmt.Errorf("agentconfig: encode a file: %w", err)
	}
	if len(encoded) > maxAnswer {
		return nil, errUnsendable
	}
	return res, nil
}

func (s *Service) write(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := s.begin(req)
	if err != nil {
		return nil, err
	}
	file, err := c.file()
	if err != nil {
		return nil, err
	}
	if file.Kind == KindManaged {
		return nil, errManaged
	}
	// The project store records its own change of hooks, together with its landing.
	if c.global() && file.Kind == KindSettings {
		return s.writeOwnSettings(ctx, c, file)
	}
	written, err := c.store.write(ctx, c.target, file, c.params.Content, c.params.IfMatch)
	if err != nil {
		return nil, err
	}
	return written, nil
}

// writeOwnSettings saves a member's own settings and, when their hooks changed, writes the
// audit entry. A save that is refused writes none.
func (s *Service) writeOwnSettings(ctx context.Context, c call, file ID) (any, error) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	previous, _, err := c.store.read(ctx, c.target, file)
	if err != nil {
		return nil, err
	}
	written, err := c.store.write(ctx, c.target, file, c.params.Content, c.params.IfMatch)
	if err != nil {
		return nil, err
	}
	findings, err := Validate(file, agent.ScopeGlobal, previous, c.params.Content)
	if err == nil && slices.Contains(findings.Changed, "hooks") && s.cfg.Audit != nil {
		// The file is saved, so a caller that gave up does not stop the entry.
		if err := s.cfg.Audit.Record(context.WithoutCancel(ctx), audit.Entry{
			MemberID: c.target.MemberID, DeviceID: c.device, Action: "agent.config", Target: file.String(),
			Detail: map[string]string{"changed": "hooks"},
		}); err != nil {
			s.cfg.Logger.Error("a change of hooks was not written to the audit log", "error_type", fmt.Sprintf("%T", err))
		}
	}
	return written, nil
}

func (s *Service) remove(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := s.begin(req)
	if err != nil {
		return nil, err
	}
	file, err := c.file()
	if err != nil {
		return nil, err
	}
	if file.Kind == KindManaged {
		return nil, errManaged
	}
	landingID, err := c.store.remove(ctx, c.target, file)
	if err != nil {
		return nil, err
	}
	return deleteResult{LandingID: landingID}, nil
}

// managedFile returns the path of the organisation's file, when the agent has one on this
// server. The path comes from the adapter, never from a request.
func (s *Service) managedFile(ctx context.Context, t Target) (string, bool, error) {
	if s.cfg.Env == nil {
		return "", false, errNotBuilt
	}
	env, err := s.cfg.Env.MemberEnv(ctx, t.MemberID)
	if err != nil {
		return "", false, err
	}
	folder := ""
	if layout, ok := t.Agent.(Layout); ok {
		if folder, err = layout.ConfigFolder(env); err != nil {
			return "", false, err
		}
	}
	for _, f := range t.Agent.ConfigFiles(agent.ScopeGlobal, folder, env) {
		if Kind(f.Kind) != KindManaged || !f.ReadOnly {
			continue
		}
		p := filepath.FromSlash(f.Path)
		if !filepath.IsAbs(p) {
			p = filepath.Join(f.Root, p)
		}
		if filepath.IsAbs(p) {
			return p, true, nil
		}
	}
	return "", false, nil
}

func (s *Service) readManaged(ctx context.Context, t Target) (readResult, error) {
	p, ok, err := s.managedFile(ctx, t)
	if err != nil {
		return readResult{}, err
	}
	if !ok {
		return readResult{}, errGlobalNotFound
	}
	root, err := confine.OpenRoot(filepath.Dir(p))
	if errors.Is(err, iofs.ErrNotExist) {
		return readResult{}, errGlobalNotFound
	}
	if err != nil {
		return readResult{}, globalFailed("opening the folder of the organisation's file", err)
	}
	defer closeRoot(root)
	data, fi, err := load(root, filepath.Base(p), maxConfig)
	if err != nil {
		return readResult{}, err
	}
	if fi == nil {
		return readResult{}, errGlobalNotFound
	}
	return readResult{Content: string(data), Etag: Etag(fi)}, nil
}
