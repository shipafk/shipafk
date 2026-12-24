package identity

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
)

const controlPrefix = "control/1\x00" // PROTOCOL 12: control plane request signed bytes

var errNotControl = errors.New("identity: not control/1 signed bytes")

// SignControl signs control plane request bytes (PROTOCOL.md section 12) with the server
// signing key. It signs only bytes that start with the control/1 prefix and its 0x00 byte
// and continue as one or more length-prefixed fields that end exactly at the last byte, so
// this method never yields a relay/1, push/1, device-cert/1 or any other signature.
func (s *Server) SignControl(signed []byte) ([]byte, error) {
	rest, ok := bytes.CutPrefix(signed, []byte(controlPrefix))
	if !ok || len(rest) == 0 {
		return nil, errNotControl
	}
	for len(rest) > 0 {
		if len(rest) < 4 {
			return nil, errNotControl
		}
		n := binary.BigEndian.Uint32(rest)
		rest = rest[4:]
		if uint64(n) > uint64(len(rest)) {
			return nil, errNotControl
		}
		rest = rest[n:]
	}
	return ed25519.Sign(s.sign, signed), nil
}
