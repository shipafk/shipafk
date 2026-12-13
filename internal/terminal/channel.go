package terminal

import (
	"context"
	"errors"
)

// Channel is the server end of one terminal channel the app opened: Read returns the
// bytes the app sent (io.EOF once the app closed the channel), Write sends bytes to the
// app, Close ends the channel from the server side.
type Channel interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
}

// ErrNotGranted refuses a terminal channel for which the connection holds no unused grant.
var ErrNotGranted = errors.New("terminal: channel not granted")

// ServeChannel binds ch, a terminal channel opened with ref on the connection of ctx, to
// the attachment that this connection's terminal.attach granted for ref (each grant binds
// one channel). It writes the replay bytes first and then the live output, passes input to
// the PTY (dropped for a read-only attachment), closes ch when the terminal ends and
// returns when the channel has ended. Without an unused grant of this connection for ref
// it returns ErrNotGranted and writes nothing.
func (s *Service) ServeChannel(ctx context.Context, ref string, ch Channel) error {
	conn := s.cfg.Conn(ctx)
	if conn == nil {
		return ErrNotGranted
	}
	key := linkKey{conn, ref}
	s.mu.Lock()
	s.sweepLocked()
	l := s.links[key]
	if l == nil || l.bound {
		s.mu.Unlock()
		return ErrNotGranted
	}
	l.bound = true
	a := l.a
	s.mu.Unlock()
	defer s.drop(key, a)

	done := make(chan struct{})
	defer close(done)
	go func() { // input; ends when the app closes its direction
		defer a.Close()
		buf := make([]byte, readChunk)
		for {
			n, err := ch.Read(buf)
			select {
			case <-done:
				return // the channel ended: later input is ignored
			default:
			}
			if n > 0 && !a.ReadOnly {
				if a.Write(buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// Replay first, then every later byte: Attach split them with no gap and no duplicate.
	// A failed write detaches, which closes Output.
	var err error
	if len(a.Replay) > 0 {
		if _, err = ch.Write(a.Replay); err != nil {
			a.Close()
		}
	}
	for b := range a.Output { // ends when the terminal ends, the app detaches or falls behind
		if err != nil {
			continue
		}
		if _, err = ch.Write(b); err != nil {
			a.Close()
		}
	}
	_ = ch.Close() // the app may already have ended the channel
	return err
}
