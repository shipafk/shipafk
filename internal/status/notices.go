package status

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/rpc"
)

// PushSender queues one notification for devices; *push.Notifier is one.
type PushSender interface {
	Notify(ctx context.Context, deviceIDs []string, category string, c push.Content) error
}

// NoticeConfig is what StartNotices needs. A nil Push sends no notification.
type NoticeConfig struct {
	DB       *sql.DB
	Notifier rpc.Notifier
	Push     PushSender
	Clock    clock.Clock
	Logger   *slog.Logger
	Read     func(context.Context) Metrics
}

// StartNotices watches the server and sends notices until ctx is cancelled. The returned
// function waits until that work has stopped. Nothing is watched yet.
func StartNotices(context.Context, NoticeConfig) (wait func()) {
	return func() {}
}
