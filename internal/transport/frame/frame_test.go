package frame_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/frame"
)

// raw builds frame bytes by hand (PROTOCOL 4.1), independent of the codec.
func raw(typ byte, ch uint32, payload []byte) []byte {
	b := make([]byte, 5, 5+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:5], ch)
	return append(b, payload...)
}

// counting returns n bytes where byte i is i mod 256 (PROTOCOL 8).
func counting(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

// classify is an independent oracle for the stateless PROTOCOL 4.4 rows, in table order
// (first match wins). "Reset" on channel 0 becomes close. Row 1 (WebSocket text, message
// over 65,535 bytes, decryption failure) belongs to the transport, not the codec.
func classify(b []byte) (ok bool, action frame.Action) {
	if len(b) < 5 {
		return false, frame.ActionClose
	}
	typ, ch, n := b[0], binary.BigEndian.Uint32(b[1:5]), len(b)-5
	reset := func() (bool, frame.Action) {
		if ch == 0 {
			return false, frame.ActionClose
		}
		return false, frame.ActionReset
	}
	switch {
	case typ < 0x01 || typ > 0x07:
		return reset()
	case n > 65514:
		return reset()
	case typ == 0x03 && n != 4:
		return reset()
	case typ >= 0x04 && typ <= 0x07 && n != 0:
		return reset()
	case ch == 0 && (typ == 0x01 || typ == 0x03 || typ == 0x04 || typ == 0x05):
		return false, frame.ActionClose
	case ch != 0 && (typ == 0x06 || typ == 0x07):
		return reset()
	}
	return true, 0
}

// wantErr decodes b and requires a *FrameError with action; for a reset it also requires
// the header's channel id, since the receiver sends RESET on that channel.
func wantErr(t *testing.T, name string, b []byte, action frame.Action) {
	t.Helper()
	f, err := frame.Decode(b)
	if err == nil {
		t.Errorf("%s: Decode accepted an invalid frame (type %d, channel %d, %d payload bytes)", name, f.Type, f.Channel, len(f.Payload))
		return
	}
	var fe *frame.FrameError
	if !errors.As(err, &fe) {
		t.Errorf("%s: Decode error is %T, want *frame.FrameError", name, err)
		return
	}
	if fe.Action != action {
		t.Errorf("%s: action %d, want %d", name, fe.Action, action)
	}
	if len(b) >= 5 && fe.Channel != binary.BigEndian.Uint32(b[1:5]) {
		t.Errorf("%s: error channel %d, want header channel %d", name, fe.Channel, binary.BigEndian.Uint32(b[1:5]))
	}
}

// wantFrame decodes b, requires typ, ch and payload, and requires Encode to give b back.
func wantFrame(t *testing.T, name string, b []byte, typ frame.Type, ch uint32, payload []byte) {
	t.Helper()
	f, err := frame.Decode(b)
	if err != nil {
		t.Errorf("%s: Decode: %v", name, err)
		return
	}
	if f.Type != typ || f.Channel != ch || !bytes.Equal(f.Payload, payload) {
		t.Errorf("%s: decoded type %d channel %d with %d payload bytes, want type %d channel %d with %d", name, f.Type, f.Channel, len(f.Payload), typ, ch, len(payload))
	}
	enc, err := frame.Encode(frame.Frame{Type: typ, Channel: ch, Payload: payload})
	if err != nil {
		t.Errorf("%s: Encode: %v", name, err)
		return
	}
	if !bytes.Equal(enc, b) {
		t.Errorf("%s: Encode gave %d bytes not equal to the expected %d bytes", name, len(enc), len(b))
	}
}

type vector struct {
	Name       string  `json:"name"`
	Type       *int    `json:"type"`
	Channel    *uint32 `json:"channel"`
	PayloadHex *string `json:"payload_hex"`
	BytesHex   string  `json:"bytes_hex"`
	Valid      bool    `json:"valid"`
	Action     *string `json:"action"`
}

func loadVectors(t testing.TB) []vector {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(testkit.Vector(t, "frames.json")))
	dec.DisallowUnknownFields()
	var file struct {
		Vectors []vector `json:"vectors"`
	}
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("frames.json: %v", err)
	}
	return file.Vectors
}

func unhex(t testing.TB, name, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("%s: bad hex: %v", name, err)
	}
	return b
}

// F-02 AC1 precursor (closing slice S14): protocol/vectors/frames.json replays byte for
// byte; every invalid case fails to decode with the listed action. The invalid case
// payload_over cannot arrive on a live link: its 65,520-byte plaintext plus the 16-byte tag
// is over the 65,535-byte Noise message limit, so PROTOCOL 4.4 row 1 closes the connection
// first. The codec still resets it when it is called directly.
func TestF02_A1_framesVectorsRoundTripAndInvalidActions(t *testing.T) {
	var valid, invalid int
	for _, v := range loadVectors(t) {
		b := unhex(t, v.Name, v.BytesHex)
		if v.Valid {
			valid++
			if v.Type == nil || v.Channel == nil || v.PayloadHex == nil || v.Action != nil {
				t.Fatalf("%s: malformed valid vector", v.Name)
			}
			wantFrame(t, v.Name, b, frame.Type(*v.Type), *v.Channel, unhex(t, v.Name, *v.PayloadHex))
			continue
		}
		invalid++
		if v.Type != nil || v.Channel != nil || v.PayloadHex != nil || v.Action == nil {
			t.Fatalf("%s: malformed invalid vector", v.Name)
		}
		switch *v.Action {
		case "reset":
			wantErr(t, v.Name, b, frame.ActionReset)
		case "close":
			wantErr(t, v.Name, b, frame.ActionClose)
		default:
			t.Fatalf("%s: unknown action %q", v.Name, *v.Action)
		}
	}
	if valid != 10 || invalid != 9 {
		t.Errorf("frames.json has %d valid and %d invalid cases, want 10 and 9", valid, invalid)
	}
}

// F-02 AC1 precursor: the PROTOCOL 4.2 examples.
func TestF02_A1_protocolExamplesRoundTrip(t *testing.T) {
	wantFrame(t, "ping", unhex(t, "ping", "0600000000"), frame.TypePing, 0, nil)
	wantFrame(t, "window", unhex(t, "window", "030000000300010000"), frame.TypeWindow, 3, []byte{0, 1, 0, 0})
	wantFrame(t, "close", unhex(t, "close", "04ffffffff"), frame.TypeClose, 0xFFFFFFFF, nil)
}

// stateless lists frame bytes over the PROTOCOL 4.4 codec rows and their boundaries.
func stateless() [][]byte {
	types := []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x7f, 0x80, 0xff}
	channels := []uint32{0, 1, 2, 3, 0x7FFFFFFF, 0xFFFFFFFF}
	lengths := []int{0, 1, 3, 4, 5, 65514, 65515}
	var out [][]byte
	for _, typ := range types {
		for _, ch := range channels {
			for _, n := range lengths {
				out = append(out, raw(typ, ch, counting(n)))
			}
		}
	}
	return out
}

// F-02 AC5 codec leg (closing slice S10): every stateless PROTOCOL 4.4 row, first match
// wins, reset on channel 0 becomes close, and every accepted frame round-trips.
func TestF02_A5_statelessRowsFirstMatchTable(t *testing.T) {
	for _, b := range stateless() {
		name := fmt.Sprintf("type %#02x channel %d payload %d", b[0], binary.BigEndian.Uint32(b[1:5]), len(b)-5)
		ok, action := classify(b)
		if ok {
			wantFrame(t, name, b, frame.Type(b[0]), binary.BigEndian.Uint32(b[1:5]), b[5:])
		} else {
			wantErr(t, name, b, action)
		}
	}
}

// F-02 AC1 precursor: Encode never produces bytes a receiver must reject (PROTOCOL 4.1
// and 4.2 define the frame): it encodes exactly the frames Decode accepts, byte for byte,
// and refuses every other one.
func TestF02_A1_encodeAcceptsOnlyFrames(t *testing.T) {
	for _, b := range stateless() {
		ok, _ := classify(b)
		enc, err := frame.Encode(frame.Frame{Type: frame.Type(b[0]), Channel: binary.BigEndian.Uint32(b[1:5]), Payload: b[5:]})
		switch {
		case ok && (err != nil || !bytes.Equal(enc, b)):
			t.Errorf("type %#02x channel %d payload %d: Encode of a valid frame failed or differs (err %v)", b[0], binary.BigEndian.Uint32(b[1:5]), len(b)-5, err)
		case !ok && err == nil:
			t.Errorf("type %#02x channel %d payload %d: Encode gave %d bytes, want an error", b[0], binary.BigEndian.Uint32(b[1:5]), len(b)-5, len(enc))
		}
	}
}

// F-02 AC5 codec leg: a payload over 65,514 bytes resets the channel (closes on channel 0).
// On a live link such a payload cannot arrive: 5 + 65,515 + 16 bytes exceed the 65,535-byte
// Noise message, so PROTOCOL 4.4 row 1 closes the connection first.
func TestF02_A5_payloadOverLimitResetAtCodec(t *testing.T) {
	wantFrame(t, "data 65514 on 1", raw(0x02, 1, counting(65514)), frame.TypeData, 1, counting(65514))
	wantErr(t, "data 65515 on 1", raw(0x02, 1, counting(65515)), frame.ActionReset)
	wantErr(t, "data 65515 on 0", raw(0x02, 0, counting(65515)), frame.ActionClose)
	wantErr(t, "open 65515 on 5", raw(0x01, 5, counting(65515)), frame.ActionReset)
	wantErr(t, "data 70000 on 0xFFFFFFFF", raw(0x02, 0xFFFFFFFF, counting(70000)), frame.ActionReset)
	wantErr(t, "data 1<<20 on 2", raw(0x02, 2, counting(1<<20)), frame.ActionReset)
}

// F-02 AC5 codec leg: a type byte outside 0x01..0x07 resets the channel (closes on 0).
func TestF02_A5_typeOutsideOneToSevenReset(t *testing.T) {
	for _, typ := range []byte{0x00, 0x08, 0x09, 0x10, 0x7f, 0x80, 0xff} {
		wantErr(t, fmt.Sprintf("type %#02x on 7", typ), raw(typ, 7, nil), frame.ActionReset)
		wantErr(t, fmt.Sprintf("type %#02x on 7 with payload", typ), raw(typ, 7, []byte("x")), frame.ActionReset)
		wantErr(t, fmt.Sprintf("type %#02x on 0", typ), raw(typ, 0, nil), frame.ActionClose)
	}
}

// F-02 AC5 codec leg: WINDOW carries exactly 4 bytes.
func TestF02_A5_windowPayloadNotFourBytesReset(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 5, 8, 65514} {
		wantErr(t, fmt.Sprintf("window %d bytes on 1", n), raw(0x03, 1, counting(n)), frame.ActionReset)
		wantErr(t, fmt.Sprintf("window %d bytes on 0", n), raw(0x03, 0, counting(n)), frame.ActionClose)
	}
	wantFrame(t, "window 0 credit", raw(0x03, 1, []byte{0, 0, 0, 0}), frame.TypeWindow, 1, []byte{0, 0, 0, 0})
	wantFrame(t, "window max credit", raw(0x03, 2, []byte{0xff, 0xff, 0xff, 0xff}), frame.TypeWindow, 2, []byte{0xff, 0xff, 0xff, 0xff})
}

// F-02 AC5 codec leg: CLOSE, RESET, PING and PONG carry no payload.
func TestF02_A5_emptyPayloadFrameTypesRejectPayload(t *testing.T) {
	wantErr(t, "close with payload on 3", raw(0x04, 3, []byte{0}), frame.ActionReset)
	wantErr(t, "reset with payload on 4", raw(0x05, 4, []byte{0}), frame.ActionReset)
	wantErr(t, "ping with payload on 0", raw(0x06, 0, []byte{0}), frame.ActionClose)
	wantErr(t, "pong with payload on 0", raw(0x07, 0, counting(4)), frame.ActionClose)
	wantFrame(t, "close on 3", raw(0x04, 3, nil), frame.TypeClose, 3, nil)
	wantFrame(t, "reset on 4", raw(0x05, 4, nil), frame.TypeReset, 4, nil)
	wantFrame(t, "pong on 0", raw(0x07, 0, nil), frame.TypePong, 0, nil)
}

// F-02 AC5 codec leg: a plaintext shorter than the 5-byte header closes the connection.
func TestF02_A5_shortPlaintextClose(t *testing.T) {
	wantErr(t, "nil", nil, frame.ActionClose)
	for n := 0; n < 5; n++ {
		wantErr(t, fmt.Sprintf("%d bytes", n), []byte{0x06, 0, 0, 0, 0}[:n], frame.ActionClose)
	}
}

// F-02 AC5 codec leg: OPEN, WINDOW, CLOSE or RESET on channel 0 closes the connection.
func TestF02_A5_dataChannelTypesOnChannel0Close(t *testing.T) {
	wantErr(t, "open on 0", raw(0x01, 0, []byte(`{"kind":"blob","ref":"b_01J0000000000000000000000D"}`)), frame.ActionClose)
	wantErr(t, "window on 0", raw(0x03, 0, []byte{0, 0, 0, 1}), frame.ActionClose)
	wantErr(t, "close on 0", raw(0x04, 0, nil), frame.ActionClose)
	wantErr(t, "reset on 0", raw(0x05, 0, nil), frame.ActionClose)
	wantFrame(t, "data on 0", raw(0x02, 0, []byte("{}")), frame.TypeData, 0, []byte("{}"))
}

// F-02 AC5 codec leg: PING or PONG on a channel other than 0 resets that channel.
func TestF02_A5_pingPongOffChannel0Reset(t *testing.T) {
	for _, ch := range []uint32{1, 2, 0xFFFFFFFF} {
		wantErr(t, fmt.Sprintf("ping on %d", ch), raw(0x06, ch, nil), frame.ActionReset)
		wantErr(t, fmt.Sprintf("pong on %d", ch), raw(0x07, ch, nil), frame.ActionReset)
	}
}

// F-02 AC5 codec leg: the event is logged without payload bytes, so no error text or
// formatted error value may hold them, on decode or on encode.
func TestF02_A5_errorsCarryNoPayloadBytes(t *testing.T) {
	s := testkit.NewSecrets()
	p := []byte(s.New(t, "payload"))
	over := append(append([]byte{}, p...), counting(65515)...)
	window := append(append([]byte{}, p...), p...)
	cases := []struct {
		name string
		f    frame.Frame
	}{
		{"close with payload", frame.Frame{Type: frame.TypeClose, Channel: 1, Payload: p}},
		{"reset with payload", frame.Frame{Type: frame.TypeReset, Channel: 2, Payload: p}},
		{"ping on 1", frame.Frame{Type: frame.TypePing, Channel: 1, Payload: p}},
		{"pong on 0", frame.Frame{Type: frame.TypePong, Channel: 0, Payload: p}},
		{"window not 4 bytes", frame.Frame{Type: frame.TypeWindow, Channel: 3, Payload: window}},
		{"unknown type", frame.Frame{Type: 0x09, Channel: 5, Payload: p}},
		{"open on 0", frame.Frame{Type: frame.TypeOpen, Channel: 0, Payload: p}},
		{"over limit", frame.Frame{Type: frame.TypeData, Channel: 1, Payload: over}},
	}
	for _, c := range cases {
		_, derr := frame.Decode(raw(byte(c.f.Type), c.f.Channel, c.f.Payload))
		_, eerr := frame.Encode(c.f)
		for where, err := range map[string]error{"decode": derr, "encode": eerr} {
			if err == nil {
				t.Errorf("%s: %s accepted it", c.name, where)
				continue
			}
			var fe *frame.FrameError
			if where == "decode" && !errors.As(err, &fe) {
				t.Errorf("%s: decode error is %T, want *frame.FrameError", c.name, err)
			}
			s.AssertAbsent(t, c.name+" "+where+" error", fmt.Appendf(nil, "%v|%+v|%#v|%s", err, err, err, err.Error()))
		}
	}
}

// F-02 AC5 "without crashing": Decode never panics; it either accepts exactly what the
// 4.4 oracle accepts (and Encode returns the same bytes) or returns a *FrameError with the
// oracle's action.
func FuzzF02_A5_decodeNeverPanics(f *testing.F) {
	for _, v := range loadVectors(f) {
		f.Add(unhex(f, v.Name, v.BytesHex))
	}
	f.Add([]byte{})
	f.Add([]byte{0x03, 0, 0, 0, 0, 0, 0, 0, 1})
	f.Fuzz(func(t *testing.T, b []byte) {
		ok, action := classify(b)
		fr, err := frame.Decode(b)
		if !ok {
			wantErr(t, "fuzz", b, action)
			return
		}
		if err != nil {
			t.Fatalf("Decode rejected a valid frame: %v", err)
		}
		enc, err := frame.Encode(fr)
		if err != nil || !bytes.Equal(enc, b) {
			t.Fatalf("Encode(Decode(b)) did not return b (err %v)", err)
		}
	})
}
