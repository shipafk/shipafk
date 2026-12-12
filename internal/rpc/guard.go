package rpc

import (
	"context"
	"encoding/json"
)

// Guard is an object-level check run after the proof step and before the
// handler (PROTOCOL 6.2 step 7). A non-nil error denies the call with
// permission_denied, whatever the error says.
type Guard func(ctx context.Context, req *Request) error

// liveCaller is p as a Caller when it is a paired, unrevoked device with a
// role, else nil.
func liveCaller(p Principal) Caller {
	c, ok := p.(Caller)
	if !ok || c.Pairing() || c.Revoked() || c.Role() < RoleViewer || c.Role() > RoleOwner {
		return nil
	}
	return c
}

// ProjectAccess allows owner and admin every project, member and viewer only
// projects with a project_access row; otherwise permission_denied.
func ProjectAccess(p Principal, projectID string) error {
	c := liveCaller(p)
	if c == nil || projectID == "" {
		return errDenied
	}
	if c.Role() >= RoleAdmin || c.HasProjectAccess(projectID) {
		return nil
	}
	return errDenied
}

// OwnDevice is the guard of a method whose params name a device_id: the
// device must belong to the calling member; memberOf finds its member.
func OwnDevice(memberOf func(ctx context.Context, deviceID string) (string, error)) Guard {
	return func(ctx context.Context, req *Request) error {
		c := liveCaller(req.Principal)
		id, ok := stringMember(req.Params, "device_id")
		if c == nil || !ok || memberOf == nil {
			return errDenied
		}
		if m, err := memberOf(ctx, id); err != nil || m == "" || m != c.MemberID() {
			return errDenied
		}
		return nil
	}
}

// ListFilter is the guard of a server-scope list method whose params may name
// a project_id: a non-null project_id must pass ProjectAccess. A null or
// absent project_id passes; the handler then lists only what the caller may
// see.
func ListFilter(_ context.Context, req *Request) error {
	var obj map[string]json.RawMessage
	if liveCaller(req.Principal) == nil || json.Unmarshal(req.Params, &obj) != nil {
		return errDenied
	}
	if raw, has := obj["project_id"]; !has || string(raw) == "null" {
		return nil
	}
	id, ok := stringMember(req.Params, "project_id")
	if !ok {
		return errDenied
	}
	return ProjectAccess(req.Principal, id)
}
