package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// Frame types (PROTOCOL.md section 4.2).
const (
	typeOpen byte = iota + 1
	typeData
	typeWindow
	typeClose
	typeReset
	typePing
	typePong
)

const (
	frameHeader     = 5
	maxFramePayload = 65514 // section 4.1
)

// Frame is one decoded frame (section 4.1).
type Frame struct {
	Type    byte
	Channel uint32
	Payload []byte
}

// FrameError is a Decode failure; Action is "reset" or "close" (section 4.4).
type FrameError struct{ Action string }

func (e *FrameError) Error() string { return "frame error: " + e.Action }

// Encode writes the section 4.1 layout. It fails only on an oversized payload.
func Encode(f Frame) ([]byte, error) {
	if len(f.Payload) > maxFramePayload {
		return nil, errors.New("frame payload over 65,514 bytes")
	}
	b := make([]byte, frameHeader, frameHeader+len(f.Payload))
	b[0] = f.Type
	binary.BigEndian.PutUint32(b[1:], f.Channel)
	return append(b, f.Payload...), nil
}

// Decode applies the rows of section 4.4 that need no connection state, first
// match wins. A reset on channel 0 closes the connection instead.
func Decode(b []byte) (Frame, error) {
	if len(b) < frameHeader {
		return Frame{}, &FrameError{"close"}
	}
	f := Frame{Type: b[0], Channel: binary.BigEndian.Uint32(b[1:frameHeader]), Payload: b[frameHeader:]}
	reset := "reset"
	if f.Channel == 0 {
		reset = "close"
	}
	switch {
	case f.Type < typeOpen || f.Type > typePong,
		len(f.Payload) > maxFramePayload,
		f.Type == typeWindow && len(f.Payload) != 4,
		f.Type >= typeClose && len(f.Payload) != 0:
		return Frame{}, &FrameError{reset}
	case f.Channel == 0 && f.Type != typeData && f.Type != typePing && f.Type != typePong:
		return Frame{}, &FrameError{"close"}
	case f.Channel != 0 && (f.Type == typePing || f.Type == typePong):
		return Frame{}, &FrameError{"reset"}
	}
	return f, nil
}

// frameVec is one frames.json case (section 8); invalid cases have null type,
// channel and payload_hex.
type frameVec struct {
	Name       string  `json:"name"`
	Type       *byte   `json:"type"`
	Channel    *uint32 `json:"channel"`
	PayloadHex *string `json:"payload_hex"`
	BytesHex   string  `json:"bytes_hex"`
	Valid      bool    `json:"valid"`
	Action     *string `json:"action"`
}

// countBytes is section 8 "counting bytes": byte i has value i mod 256.
func countBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

// frameVectors builds frames.json: the valid cases, which must round-trip
// through Encode and Decode, then the invalid cases, which must fail Decode
// with their action.
func frameVectors() ([]frameVec, error) {
	valid := []struct {
		name string
		f    Frame
	}{
		{"open", Frame{typeOpen, 1, []byte(`{"kind":"blob","ref":"` + idBlob + `"}`)}},
		{"data_control", Frame{typeData, 0, []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)}},
		{"data_empty", Frame{typeData, 3, nil}},
		{"data_max", Frame{typeData, 2, countBytes(maxFramePayload)}},
		{"data_max_channel", Frame{typeData, 4294967295, []byte{0}}},
		{"window", Frame{typeWindow, 1, []byte{0, 4, 0, 0}}},
		{"close", Frame{typeClose, 4294967295, nil}},
		{"reset", Frame{typeReset, 2, nil}},
		{"ping", Frame{typePing, 0, nil}},
		{"pong", Frame{typePong, 0, nil}},
	}
	invalid := []struct {
		name   string
		b      []byte
		action string
	}{
		{"short", []byte{6, 0, 0, 0}, "close"},
		{"type_unknown", []byte{8, 0, 0, 0, 1}, "reset"},
		{"type_unknown_control", []byte{8, 0, 0, 0, 0}, "close"},
		{"payload_over", append([]byte{2, 0, 0, 0, 1}, countBytes(maxFramePayload+1)...), "reset"},
		{"window_short", []byte{3, 0, 0, 0, 1, 0, 0, 0}, "reset"},
		{"window_control", []byte{3, 0, 0, 0, 0, 0, 4, 0, 0}, "close"},
		{"close_payload", []byte{4, 0, 0, 0, 1, 0}, "reset"},
		{"ping_data_channel", []byte{6, 0, 0, 0, 1}, "reset"},
		{"open_control", []byte{1, 0, 0, 0, 0, 0x7b, 0x7d}, "close"},
	}
	var out []frameVec
	for _, c := range valid {
		b, err := Encode(c.f)
		if err != nil {
			return nil, fmt.Errorf("frame %s: %w", c.name, err)
		}
		d, err := Decode(b)
		if err != nil || d.Type != c.f.Type || d.Channel != c.f.Channel || !bytes.Equal(d.Payload, c.f.Payload) {
			return nil, fmt.Errorf("frame %s does not decode to itself", c.name)
		}
		p := hexOf(c.f.Payload)
		out = append(out, frameVec{Name: c.name, Type: &c.f.Type, Channel: &c.f.Channel, PayloadHex: &p, BytesHex: hexOf(b), Valid: true})
	}
	for _, c := range invalid {
		var fe *FrameError
		if _, err := Decode(c.b); !errors.As(err, &fe) || fe.Action != c.action {
			return nil, fmt.Errorf("frame %s: Decode does not fail with %s", c.name, c.action)
		}
		out = append(out, frameVec{Name: c.name, BytesHex: hexOf(c.b), Action: &c.action})
	}
	return out, nil
}
