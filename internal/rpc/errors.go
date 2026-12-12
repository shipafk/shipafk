package rpc

import "encoding/json"

// The other JSON-RPC error codes of PROTOCOL.md section 6.2.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeInvalidParams  = -32602
)

// maxMessage is the largest channel-0 message: one frame payload
// (PROTOCOL.md section 5).
const maxMessage = 65514

// The router's own answers. Messages are fixed English text and never quote
// the request, so no secret value can reach them.
var (
	errNotJSON    = &Error{Code: codeParseError, DataCode: "invalid_argument", Message: "The message is not valid JSON."}
	errNotRequest = &Error{Code: codeInvalidRequest, DataCode: "invalid_argument", Message: "The message is not a valid request."}
	errBadParams  = &Error{Code: codeInvalidParams, DataCode: "invalid_argument", Message: "The parameters are not valid for this method."}
	errRevoked    = &Error{Code: codeServerError, DataCode: "permission_denied", Message: "This device has been removed from the server."}
	errUnhandled  = &Error{Code: codeServerError, DataCode: "unavailable", Message: "This is not available on this server yet."}
	errInternal   = &Error{Code: codeServerError, DataCode: "internal", Message: "Something went wrong on the server."}
)

type wireData struct {
	Code         string `json:"code"`
	RequiredRole string `json:"required_role,omitempty"`
}

type wireError struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Data    wireData `json:"data"`
}

type wireResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id"` // null when the request id is unknown
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`
}

// errorAnswer encodes an error response; id nil encodes as null.
func errorAnswer(id *int64, e *Error) []byte {
	out, _ := json.Marshal(wireResponse{JSONRPC: "2.0", ID: id, Error: &wireError{
		Code: e.Code, Message: e.Message, Data: wireData{Code: e.DataCode, RequiredRole: e.RequiredRole},
	}})
	return out
}

// resultAnswer encodes a result response; result is a JSON object.
func resultAnswer(id int64, result json.RawMessage) []byte {
	out, _ := json.Marshal(wireResponse{JSONRPC: "2.0", ID: &id, Result: result})
	return out
}
