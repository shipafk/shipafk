// The attachments of a session: session.attach.begin and the paths a prompt names.
package session

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

// Prompt does not name attachments yet, so this keeps the resolver counted as used.
var _ = (*Service).resolveAttachments

func (s *Service) handleAttachBegin(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

// resolveAttachments returns the absolute paths of the attachments ids of a session. No
// attachment can be received yet, so it refuses.
func (s *Service) resolveAttachments(ctx context.Context, sessionID string, ids []string) ([]string, error) {
	return nil, errUnavailable
}
