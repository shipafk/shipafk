package identity

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
)

const pushPrefix = "push/1\x00" // PROTOCOL 11.1: push gateway request signed bytes

var errNotPush = errors.New("identity: not push/1 signed bytes")

// SignPush signs push gateway request bytes (PROTOCOL.md 11.1) with the server signing key.
// It signs only bytes that start with the push/1 prefix and its 0x00 byte and continue as
// one or more length-prefixed fields that end exactly at the last byte, so this method never
// yields a relay/1, device-cert/1 or any other signature (PUSH-WIRE).
func (s *Server) SignPush(signed []byte) ([]byte, error) {
	rest, ok := bytes.CutPrefix(signed, []byte(pushPrefix))
	if !ok || len(rest) == 0 {
		return nil, errNotPush
	}
	for len(rest) > 0 {
		if len(rest) < 4 {
			return nil, errNotPush
		}
		n := binary.BigEndian.Uint32(rest)
		rest = rest[4:]
		if uint64(n) > uint64(len(rest)) {
			return nil, errNotPush
		}
		rest = rest[n:]
	}
	return ed25519.Sign(s.sign, signed), nil
}
