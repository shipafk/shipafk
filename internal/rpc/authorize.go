// Package rpc holds the permission table generated from protocol/schema
// (permissions_gen.go, written by protocol/cmd/rpcgen) and the one
// authorization check every RPC goes through.
package rpc

import "fmt"

// JSON-RPC error codes of PROTOCOL.md section 6.2.
const (
	codeMethodNotFound = -32601
	codeServerError    = -32000
)

// Error is a denied call: the JSON-RPC error.code, error.data.code and, for a
// role denial, error.data.required_role ("" when absent).
type Error struct {
	Code         int
	DataCode     string
	RequiredRole string
	Message      string
}

func (e *Error) Error() string { return e.Message }

// Authorize is PROTOCOL.md section 6.2 steps 2 and 3 for one request: nil
// means allowed, otherwise the error is an *Error.
func Authorize(method string, pairing bool, role Role) error {
	info, known := Lookup(method)
	return authorize(info, known, pairing, role)
}

// authorize applies steps 2 and 3 to a table row; known is false for a method
// that is not in the schema. Anything not explicitly allowed is denied.
func authorize(info MethodInfo, known, pairing bool, role Role) error {
	deny := func(requiredRole, msg string) error {
		return &Error{Code: codeServerError, DataCode: "permission_denied", RequiredRole: requiredRole, Message: msg}
	}
	switch {
	case !known:
		return &Error{Code: codeMethodNotFound, DataCode: "permission_denied", Message: "This method does not exist."}
	case pairing && info.Pairing:
		return nil
	case pairing:
		return &Error{Code: codeServerError, DataCode: "unauthenticated", Message: "This device is not paired yet."}
	case info.Pairing:
		return deny("", "This device is already paired.")
	case info.MinRole < RoleViewer || info.MinRole > RoleOwner:
		return deny("", "This method is not available.")
	case role < RoleViewer || role > RoleOwner:
		return deny(info.MinRole.String(), "Your device has no role on this server.")
	case role < info.MinRole:
		return deny(info.MinRole.String(), fmt.Sprintf("Your role (%s) cannot do this.", role))
	}
	return nil
}
