package rpc

import (
	"context"
	"encoding/json"
)

// Caller is a Principal with the identity that PROTOCOL 6.2 step 5, the
// guards and the event audiences read. A Principal that is not a Caller
// fails every object-level check.
type Caller interface {
	Principal
	MemberID() string
	DeviceID() string
	// HasProjectAccess reports a project_access row of this member.
	HasProjectAccess(projectID string) bool
}

// Target is the object a ScopeKey id names.
type Target struct {
	ProjectID string
	SessionID string
}

// Resolver finds the target named by id, the value of a ScopeKey member of
// the validated params. Any error denies.
type Resolver func(ctx context.Context, id string) (Target, error)

// errDenied is a failed access check of step 5 or a guard: permission_denied
// without required_role, so it never tells what the caller is missing.
var errDenied = &Error{Code: codeServerError, DataCode: "permission_denied", Message: "You do not have access to this."}

// SetResolver registers res for the params member key (a MethodInfo.ScopeKey).
// A key without a resolver denies every method scoped by it.
func (r *Router) SetResolver(key string, res Resolver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolvers == nil {
		r.resolvers = map[string]Resolver{}
	}
	r.resolvers[key] = res
}

// resolveScope is PROTOCOL 6.2 step 5 target resolution for one request:
// server scope resolves nothing; project and session scope read the ScopeKey
// member of the validated params and resolve it. Anything else denies.
func (r *Router) resolveScope(ctx context.Context, info MethodInfo, params json.RawMessage) (Target, error) {
	switch info.Scope {
	case ScopeServer:
		return Target{}, nil
	case ScopeProject, ScopeSession:
	default:
		return Target{}, errDenied
	}
	id, ok := stringMember(params, info.ScopeKey)
	if !ok {
		return Target{}, errDenied
	}
	t, err := r.resolve(ctx, info.ScopeKey, id)
	if err != nil || (info.Scope == ScopeSession && t.SessionID == "") {
		return Target{}, errDenied
	}
	return t, nil
}

// resolve runs the resolver of key; a missing resolver, an error or a target
// without a project denies.
func (r *Router) resolve(ctx context.Context, key, id string) (Target, error) {
	r.mu.RLock()
	res := r.resolvers[key]
	r.mu.RUnlock()
	if res == nil {
		return Target{}, errDenied
	}
	t, err := res(ctx, id)
	if err != nil || t.ProjectID == "" {
		return Target{}, errDenied
	}
	return t, nil
}

// access is step 5 for one request: the target is resolved, its project must
// pass ProjectAccess and, for a method with a root, a session root must be a
// session of that project (RootInProject). action.list alone may leave its root out.
func (r *Router) access(ctx context.Context, info MethodInfo, req *Request) error {
	t, err := r.resolveScope(ctx, info, req.Params)
	if err != nil {
		return errDenied
	}
	if info.Scope == ScopeServer {
		return nil
	}
	if ProjectAccess(req.Principal, t.ProjectID) != nil {
		return errDenied
	}
	if info.HasRoot {
		// The schema makes root optional on action.list only: without it the main checkout is meant.
		if _, ok := stringMember(req.Params, "root"); !ok && info.Name == "action.list" {
			return nil
		}
		return r.rootInProject(ctx, t.ProjectID, req.Params)
	}
	return nil
}

// rootInProject allows the root "main" or a session id whose session belongs
// to projectID; an absent root or an unresolvable session denies.
func (r *Router) rootInProject(ctx context.Context, projectID string, params json.RawMessage) error {
	root, ok := stringMember(params, "root")
	if !ok {
		return errDenied
	}
	if root == "main" {
		return nil
	}
	if t, err := r.resolve(ctx, "session_id", root); err != nil || t.ProjectID != projectID {
		return errDenied
	}
	return nil
}

// stringMember is the params member key when it is a non-empty string; ok is
// false when it is absent, null, empty or of another type.
func stringMember(params json.RawMessage, key string) (string, bool) {
	var obj map[string]json.RawMessage
	if key == "" || json.Unmarshal(params, &obj) != nil {
		return "", false
	}
	var s string
	raw := obj[key]
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil || s == "" {
		return "", false
	}
	return s, true
}
