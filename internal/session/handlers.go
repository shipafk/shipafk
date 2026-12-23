package session

import (
	"context"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Register registers the session methods on r, each behind the sessions switch. The
// project_id and session_id scope resolvers are the ones the project and terminal modules
// set.
func (s *Service) Register(r *rpc.Router) {
	for name, h := range map[string]rpc.Handler{
		"session.start":           s.handleStart,
		"session.list":            s.handleList,
		"session.get":             s.handleGet,
		"session.prompt":          s.handlePrompt,
		"session.interrupt":       s.handleInterrupt,
		"session.end":             s.handleEnd,
		"session.resume":          s.handleResume,
		"session.rename":          s.handleRename,
		"session.worktree.remove": s.handleWorktreeRemove,
	} {
		r.Register(name, s.cfg.Features.Wrap(feature.Sessions, h))
	}
}

func (s *Service) handleStart(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

func (s *Service) handleList(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

func (s *Service) handleGet(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

func (s *Service) handlePrompt(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

func (s *Service) handleInterrupt(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

func (s *Service) handleEnd(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

func (s *Service) handleResume(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

func (s *Service) handleRename(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}

func (s *Service) handleWorktreeRemove(context.Context, *rpc.Request) (any, error) {
	return nil, errUnavailable
}
