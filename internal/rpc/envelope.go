package rpc

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"strconv"
	"sync"

	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/protocol"
)

// schemas is the embedded protocol schema set: the envelope and every
// method's params are validated against it.
var schemas = sync.OnceValues(func() (*jsonschema.Set, error) {
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		return nil, err
	}
	return jsonschema.Load(sub)
})

// maxID is the largest request id (PROTOCOL.md section 6.1).
const maxID = 1<<53 - 1

// envelope is a message that passed step 1: a request. params and proof are
// the raw bytes as received; proof is nil when the request carries none.
type envelope struct {
	id     int64
	method string
	params json.RawMessage
	proof  json.RawMessage
}

// classify is step 1 of PROTOCOL.md section 6.2, the classification of
// section 6.1, first match wins. It returns the request, or else the encoded
// error answer; both are nil for a notification, which is discarded.
func classify(set *jsonschema.Set, msg []byte) (*envelope, []byte) {
	if !json.Valid(msg) {
		return nil, errorAnswer(nil, errNotJSON)
	}
	var obj map[string]json.RawMessage
	if bytes.TrimLeft(msg, " \t\r\n")[0] != '{' || json.Unmarshal(msg, &obj) != nil {
		return nil, errorAnswer(nil, errNotRequest) // a batch or a scalar
	}
	if set.Validate("rpc.request.payload", msg) == nil {
		var method string
		id := validID(obj["id"])
		if id == nil || json.Unmarshal(obj["method"], &method) != nil {
			return nil, errorAnswer(id, errNotRequest)
		}
		return &envelope{id: *id, method: method, params: obj["params"], proof: obj["proof"]}, nil
	}
	if _, has := obj["id"]; !has {
		obj["id"] = json.RawMessage("0")
		if withID, err := json.Marshal(obj); err == nil && set.Validate("rpc.request.payload", withID) == nil {
			return nil, nil // a notification: discarded unanswered
		}
		return nil, errorAnswer(nil, errNotRequest)
	}
	return nil, errorAnswer(validID(obj["id"]), errNotRequest)
}

// validID is the id when raw is a valid request id (an integer 0 to 2^53-1),
// else nil. raw is one JSON value without surrounding space, so only integer
// tokens parse.
func validID(raw json.RawMessage) *int64 {
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n < 0 || n > maxID {
		return nil
	}
	return &n
}
