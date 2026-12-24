package audit

import (
	"context"
	"log/slog"
)

// Prune deletes the entries that are past their retention time and returns how many went.
func (l *Log) Prune(context.Context) (int64, error) {
	return 0, errNotBuilt
}

// StartRetention prunes the log in the background until ctx is cancelled. The returned
// function waits until that work has stopped. Nothing is started yet.
func (l *Log) StartRetention(context.Context, *slog.Logger) (wait func()) {
	return func() {}
}
