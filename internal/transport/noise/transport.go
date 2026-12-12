package noise

import (
	"errors"

	flynn "github.com/flynn/noise"
)

// maxFrame is the largest plaintext of one transport message: the 65,535-byte
// message limit (PROTOCOL 5) minus the 16-byte ChaChaPoly tag.
const maxFrame = flynn.MaxMsgLen - 16

// The errors are fixed strings: they never carry frame, ciphertext or key bytes.
var (
	errClosed      = errors.New("noise: secure transport is closed")
	errFrameSize   = errors.New("noise: frame is over 65,519 bytes")
	errMessageSize = errors.New("noise: transport message is over 65,535 bytes")
	errNonceLimit  = errors.New("noise: nonce limit reached")
	errEncrypt     = errors.New("noise: transport message does not encrypt")
	errDecrypt     = errors.New("noise: transport message does not decrypt")
)

// Seal encrypts one frame into one Noise transport message with the next send
// nonce (PROTOCOL 3.8). Seal and Open may run at the same time. The first
// failure of either closes the session: every later Seal and Open fails, so no
// nonce is reused or skipped and the caller closes the connection.
func (s *Session) Seal(frame []byte) ([]byte, error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	switch {
	case s.closed.Load():
		return nil, errClosed
	case len(frame) > maxFrame: // checked here: flynn/noise does not enforce it
		return s.fail(errFrameSize)
	case s.send.Nonce() > flynn.MaxNonce: // no rekey; 2^64-1 is never used
		return s.fail(errNonceLimit)
	}
	m, err := s.send.Encrypt(nil, nil, frame)
	if err != nil {
		return s.fail(errEncrypt)
	}
	return m, nil
}

// Open decrypts one Noise transport message with the next receive nonce and
// returns the frame it carries (PROTOCOL 3.8). A message over 65,535 bytes is
// refused before decryption; any failure closes the session (PROTOCOL 4.4 row 1).
func (s *Session) Open(msg []byte) ([]byte, error) {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	switch {
	case s.closed.Load():
		return nil, errClosed
	case len(msg) > flynn.MaxMsgLen:
		return s.fail(errMessageSize)
	case s.recv.Nonce() > flynn.MaxNonce:
		return s.fail(errNonceLimit)
	}
	frame, err := s.recv.Decrypt(nil, nil, msg)
	if err != nil {
		return s.fail(errDecrypt)
	}
	return frame, nil
}

func (s *Session) fail(err error) ([]byte, error) {
	s.closed.Store(true)
	return nil, err
}
