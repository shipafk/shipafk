package conn

import (
	"context"
	"log/slog"
	"sync"

	"github.com/shipafk/shipafk/internal/transport/noise"
)

// Secure is the secure transport of one accepted connection: one frame per message.
// Nonces are implicit in message order, so Seal plus send, and receive plus Open, each
// run under their own lock. Any failure closes the connection.
type Secure struct {
	sock    *Socket
	sess    *noise.Session
	link    Link
	log     *slog.Logger
	readMu  sync.Mutex
	writeMu sync.Mutex
}

// ReadFrame returns the plaintext of the next frame. A text message, a message over
// 65,535 bytes or one that fails to decrypt closes the connection (PROTOCOL 4.4).
// Cancelling ctx closes the connection.
func (s *Secure) ReadFrame(ctx context.Context) ([]byte, error) {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	msg, err := s.sock.read(ctx)
	if err != nil {
		logRow(s.log, "transport", err)
		_ = s.sock.Close()
		return nil, err
	}
	pt, err := s.sess.Open(msg)
	if err != nil {
		// noise transport errors are fixed strings without message or key bytes.
		s.log.Warn("conn: closing connection", "phase", "transport", "reason", err.Error())
		_ = s.sock.Close()
		return nil, err
	}
	return pt, nil
}

// WriteFrame sends one frame plaintext. Any failure closes the connection.
func (s *Secure) WriteFrame(ctx context.Context, plaintext []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	msg, err := s.sess.Seal(plaintext)
	if err == nil {
		err = s.sock.write(ctx, msg)
	}
	if err != nil {
		_ = s.sock.Close()
	}
	return err
}

// Session returns the accepted handshake.
func (s *Secure) Session() *noise.Session { return s.sess }

// Link returns how the connection reached the daemon.
func (s *Secure) Link() Link { return s.link }

// Close closes the connection.
func (s *Secure) Close() error { return s.sock.Close() }
