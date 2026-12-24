package audit

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

const (
	retention  = 365 * 24 * time.Hour
	pruneEvery = 24 * time.Hour
	// pruneStep is the most entries one statement deletes, so that writers of new entries
	// never wait long for the database.
	pruneStep = 500
)

// Prune deletes the entries that are past their retention time and returns how many went.
// On an error the number counts what was deleted before it.
func (l *Log) Prune(ctx context.Context) (int64, error) {
	cutoff := l.clk.Now().Add(-retention).UnixMilli()
	var total int64
	for {
		res, err := l.db.ExecContext(ctx,
			`DELETE FROM audit_log WHERE id IN (SELECT id FROM audit_log WHERE ts < ? ORDER BY id LIMIT ?)`, cutoff, pruneStep)
		if err != nil {
			return total, fmt.Errorf("audit: prune: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("audit: prune: %w", err)
		}
		total += n
		if n < pruneStep {
			return total, nil
		}
	}
}

// StartRetention prunes the log in the background, at once and then once a day, until ctx
// is cancelled. The returned function waits until that work has stopped.
func (l *Log) StartRetention(ctx context.Context, logger *slog.Logger) (wait func()) {
	done := make(chan struct{})
	tick := l.clk.NewTicker(pruneEvery)
	go func() {
		defer close(done)
		defer tick.Stop()
		for {
			if _, err := l.Prune(ctx); err != nil && ctx.Err() == nil {
				logger.Warn("audit retention failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C():
			}
		}
	}()
	return func() { <-done }
}
