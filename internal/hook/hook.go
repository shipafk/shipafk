// Package hook is the local endpoint an agent's hook command calls. Each session has its
// own token, and one handler answers the calls. It knows nothing about any agent.
//
// The endpoint is a unix socket at platform Layout.Hook on Linux and macOS and a per-user
// named pipe on Windows, both through platform.Local. A connection carries one request
// and one reply, each a single JSON line:
//
//	request: {"token":"<token>","session_id":"<id>","event":{<raw hook JSON>}}\n
//	reply:   <the JSON the hook command prints, or {}>\n
//
// A request line holds at most MaxRequestBytes bytes before its newline and must arrive
// within 5 seconds. The caller keeps the connection open until it has the reply: closing
// it cancels the call. Every refusal is {}. Tokens and events are never logged.
package hook

import (
	"context"
	"log/slog"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/platform"
)

// MaxRequestBytes caps one request line, newline excluded.
const MaxRequestBytes = 8 << 20

// Handler answers one hook event of a session with the bytes the hook command prints.
type Handler interface {
	Hook(ctx context.Context, sessionID string, ev agent.HookEvent) ([]byte, error)
}

// Config is what a Server is built from.
type Config struct {
	Layout platform.Layout // Layout.Hook is the endpoint, Layout.Run holds the socket
	Logger *slog.Logger    // nil: logs nowhere
	Clock  clock.Clock     // nil: the real clock
}
