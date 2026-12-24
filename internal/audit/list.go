package audit

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

var errNotBuilt = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This is not available on this server yet."}

// Filter selects and pages the entries of List. A nil BeforeID starts at the newest entry;
// an empty MemberID or Action and a zero BeforeTS (Unix milliseconds) do not narrow the list.
type Filter struct {
	BeforeID *int64
	Limit    int
	MemberID string
	Action   string
	BeforeTS int64
}

// Listed is one entry as audit.list shows it (protocol/schema/audit.json). A nil pointer
// encodes as null.
type Listed struct {
	ID     int64   `json:"id"`
	TS     int64   `json:"ts"`
	Member *string `json:"member"`
	Device *string `json:"device"`
	Action string  `json:"action"`
	Target *string `json:"target"`
}

// List returns the entries f selects, newest first.
func (l *Log) List(context.Context, Filter) ([]Listed, error) {
	return nil, errNotBuilt
}

// ListRPC is audit.list (admin and above).
func (l *Log) ListRPC(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}
