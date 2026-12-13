package conn

import (
	"context"
	"sync"
	"time"
)

// CloseDeviceAfterFlush closes every registered connection of deviceID once it has
// written to its socket every frame that was sendable when the call began (channel-0
// events and answers in queue order; DATA still waiting for credit is not waited for),
// or once timeout has passed or ctx is done, whichever comes first; the socket is
// closed in every case. The connections are unregistered at once, so none of them
// receives another event, and each is closed before it returns.
func (r *Registry) CloseDeviceAfterFlush(ctx context.Context, deviceID string, timeout time.Duration) {
	gone := r.take(deviceID)
	if len(gone) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, s := range gone {
		wg.Go(func() {
			s.flush(ctx)
			r.closeDevice(s)
		})
	}
	wg.Wait()
}

// flush returns once the writer has written every frame that was sendable when flush
// was called, or when ctx is done or the connection has ended.
func (s *served) flush(ctx context.Context) {
	s.mu.Lock()
	if s.drained == nil {
		s.drained = make(chan struct{})
	}
	drained := s.drained
	s.mu.Unlock()
	s.wake()
	select {
	case <-drained:
	case <-ctx.Done():
	case <-s.done:
	}
}
