// The methods that read the events of a session: session.events and session.event.blob.
// They are registered here together with session.attach.begin.
package session

import (
	"context"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// RegisterEventMethods registers session.events, session.event.blob and
// session.attach.begin on r, each behind the sessions switch. The session_id scope resolver
// is the one Register relies on.
func (s *Service) RegisterEventMethods(r *rpc.Router) {
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.cfg.Features.Wrap(feature.Sessions, h))
	}
	handle("session.events", s.handleEvents)
	handle("session.event.blob", s.handleEventBlob)
	handle("session.attach.begin", s.handleAttachBegin)
}

func (s *Service) handleEvents(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

func (s *Service) handleEventBlob(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}
