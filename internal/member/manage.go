package member

import (
	"context"
	"encoding/json"

	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/rpc"
)

// CtlTransfer is the control command that hands the server to another member. It is served
// only on the local control channel, never over RPC.
const CtlTransfer = "owner.transfer"

// TransferParams is what CtlTransfer takes: the member who becomes the owner, as typed on
// the command line.
type TransferParams struct {
	Member string `json:"member"`
}

var errNotBuilt = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This is not available on this server yet."}

// MemberUpdate is member.update (admin and above): a member's role, project access or both.
func (s *Service) MemberUpdate(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

// MemberRemove is member.remove (admin and above): the member leaves the server.
func (s *Service) MemberRemove(context.Context, *rpc.Request) (any, error) {
	return nil, errNotBuilt
}

// CtlOwnerTransfer answers CtlTransfer.
func (s *Service) CtlOwnerTransfer(context.Context, json.RawMessage) (any, error) {
	return nil, &ctl.Error{Code: errNotBuilt.DataCode, Message: errNotBuilt.Message}
}
