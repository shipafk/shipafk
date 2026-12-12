// Package frame encodes and decodes the frames of PROTOCOL 4.1 and 4.2 and reports the
// stateless PROTOCOL 4.4 rows as a *FrameError carrying the reset or close action.
// Channel state (parity, high-water marks, credit) belongs to the mux, not to this package.
package frame

import (
	"encoding/binary"
	"fmt"
)

// Type is the frame type byte (PROTOCOL 4.2).
type Type uint8

const (
	TypeOpen   Type = 0x01
	TypeData   Type = 0x02
	TypeWindow Type = 0x03
	TypeClose  Type = 0x04
	TypeReset  Type = 0x05
	TypePing   Type = 0x06
	TypePong   Type = 0x07
)

const (
	HeaderLen  = 5     // type byte plus 4-byte big-endian channel id
	MaxPayload = 65514 // 65,535 - 16 (tag) - 5 (header)
)

// Frame is one decoded frame.
type Frame struct {
	Type    Type
	Channel uint32
	Payload []byte
}

// Action is the PROTOCOL 4.4 outcome of an invalid frame.
type Action uint8

const (
	ActionReset Action = 1 // send RESET on Channel and drop it
	ActionClose Action = 2 // close the connection
)

func (a Action) String() string {
	switch a {
	case ActionReset:
		return "reset"
	case ActionClose:
		return "close"
	}
	return fmt.Sprintf("action(%d)", uint8(a))
}

// FrameError reports an invalid frame: the PROTOCOL 4.4 row that matched (Reason), the
// action the receiver takes and the header's channel id (0 when there is no header).
// It never carries payload bytes, so it is safe to log.
type FrameError struct {
	Action  Action
	Channel uint32
	Reason  string
}

func (e *FrameError) Error() string {
	return fmt.Sprintf("frame: %s on channel %d: %s", e.Reason, e.Channel, e.Action)
}

// check applies the stateless PROTOCOL 4.4 rows after the header row, in table order
// (first match wins); a reset on channel 0 becomes a close. n is the payload length.
func check(t Type, ch uint32, n int) error {
	reason := ""
	switch {
	case t < TypeOpen || t > TypePong:
		reason = "type outside 0x01-0x07"
	case n > MaxPayload:
		reason = "payload over 65514 bytes"
	case t == TypeWindow && n != 4:
		reason = "WINDOW payload not 4 bytes"
	case t >= TypeClose && n != 0:
		reason = "payload on an empty-payload type"
	case ch == 0 && t != TypeData && t != TypePing && t != TypePong:
		return &FrameError{Action: ActionClose, Channel: ch, Reason: "data-channel type on channel 0"}
	case ch != 0 && (t == TypePing || t == TypePong):
		reason = "PING or PONG off channel 0"
	default:
		return nil
	}
	if ch == 0 {
		return &FrameError{Action: ActionClose, Channel: ch, Reason: reason}
	}
	return &FrameError{Action: ActionReset, Channel: ch, Reason: reason}
}

// Encode returns the wire bytes of f. It refuses, with the *FrameError Decode would
// return, every frame a receiver must reject.
func Encode(f Frame) ([]byte, error) {
	if err := check(f.Type, f.Channel, len(f.Payload)); err != nil {
		return nil, err
	}
	b := make([]byte, HeaderLen, HeaderLen+len(f.Payload))
	b[0] = byte(f.Type)
	binary.BigEndian.PutUint32(b[1:HeaderLen], f.Channel)
	return append(b, f.Payload...), nil
}

// Decode parses one frame plaintext. It does not allocate: the returned Payload aliases b
// (nil when empty), so a caller that reuses b must copy the payload first.
func Decode(b []byte) (Frame, error) {
	if len(b) < HeaderLen {
		return Frame{}, &FrameError{Action: ActionClose, Reason: "plaintext shorter than 5 bytes"}
	}
	f := Frame{Type: Type(b[0]), Channel: binary.BigEndian.Uint32(b[1:HeaderLen])}
	if err := check(f.Type, f.Channel, len(b)-HeaderLen); err != nil {
		return Frame{}, err
	}
	if len(b) > HeaderLen {
		f.Payload = b[HeaderLen:len(b):len(b)]
	}
	return f, nil
}
