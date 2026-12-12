package mux_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

// Frame type bytes (PROTOCOL 4.2), written out so the tests do not lean on the codec.
const (
	tOpen   byte = 0x01
	tData   byte = 0x02
	tWindow byte = 0x03
	tClose  byte = 0x04
	tReset  byte = 0x05
	tPing   byte = 0x06
	tPong   byte = 0x07
)

const (
	initialCredit = 262144     // PROTOCOL 4.5
	maxCredit     = 4294967295 // PROTOCOL 4.5
	maxPayload    = 65514      // PROTOCOL 4.1
	windowStep    = 65536      // APPS-MUX-POLICY (a)
	ulid          = "01JABCDEFGHJKMNPQRSTVWXYZ0"
)

// raw builds frame bytes by hand (PROTOCOL 4.1).
func raw(typ byte, ch uint32, payload []byte) []byte {
	b := make([]byte, 5, 5+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:5], ch)
	return append(b, payload...)
}

func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

func openJSON(kind, ref string) []byte {
	return []byte(`{"kind":"` + kind + `","ref":"` + ref + `"}`)
}

func counting(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7)
	}
	return b
}

// allowAll grants every OPEN; the mux still refuses what 4.2 and 4.3 refuse.
type allowAll struct{}

func (allowAll) Allow(kind, ref string) bool { return true }

// only grants exactly the listed "kind ref" pairs.
type only map[string]bool

func (g only) Allow(kind, ref string) bool { return g[kind+" "+ref] }

type harness struct {
	t   *testing.T
	m   *mux.Mux
	sec *testkit.Secrets
	log *testkit.Capture
}

func newHarness(t *testing.T, side mux.Side, g mux.Grants) *harness {
	t.Helper()
	sec := testkit.NewSecrets()
	capt := sec.NewCapture()
	h := &harness{t: t, sec: sec, log: capt}
	h.m = mux.New(mux.Config{Side: side, Grants: g, Logger: capt.Logger()})
	t.Cleanup(func() { capt.AssertNoSecrets(t) })
	return h
}

func server(t *testing.T) *harness { return newHarness(t, mux.Server, allowAll{}) }

// recv feeds one plaintext that must not close the connection.
func (h *harness) recv(b []byte) mux.Event {
	h.t.Helper()
	ev, err := h.m.Receive(b)
	if err != nil {
		h.t.Fatalf("Receive(%d bytes): unexpected error %v", len(b), err)
	}
	return ev
}

// isClose reports whether err is the connection-close outcome: a *frame.FrameError with
// ActionClose.
func isClose(err error) bool {
	var fe *frame.FrameError
	return errors.As(err, &fe) && fe.Action == frame.ActionClose
}

// wantClose checks the error of a Receive that must close the connection, and that no
// RESET on channel 0 is ever queued.
func (h *harness) wantClose(err error) {
	h.t.Helper()
	if !isClose(err) {
		h.t.Fatalf("err = %v, want *frame.FrameError with action close", err)
	}
	h.sec.AssertAbsent(h.t, "close error", []byte(err.Error()))
	for _, f := range h.drain() {
		if f.Channel == 0 && f.Type == frame.TypeReset {
			h.t.Fatalf("RESET queued on channel 0; channel 0 errors close the connection")
		}
	}
}

// drain pulls every frame Next hands out and reports each Sent at once (an instant
// socket), so the in-flight cap never stalls it.
func (h *harness) drain() []frame.Frame {
	h.t.Helper()
	var out []frame.Frame
	for {
		f, ok := h.m.Next()
		if !ok {
			return out
		}
		h.m.Sent(f)
		if _, err := frame.Encode(f); err != nil {
			h.t.Fatalf("Next returned a frame the codec refuses: %v", err)
		}
		out = append(out, f)
		if len(out) > 1<<16 {
			h.t.Fatalf("Next never ran dry")
		}
	}
}

func (h *harness) wantNothing(why string) {
	h.t.Helper()
	if fs := h.drain(); len(fs) != 0 {
		h.t.Fatalf("%s: want no frame, got %s", why, describe(fs))
	}
}

func (h *harness) wantOnlyReset(ch uint32, why string) {
	h.t.Helper()
	fs := h.drain()
	if len(fs) != 1 || fs[0].Type != frame.TypeReset || fs[0].Channel != ch || len(fs[0].Payload) != 0 {
		h.t.Fatalf("%s: want exactly RESET on channel %d, got %s", why, ch, describe(fs))
	}
}

// openPeer feeds a valid peer OPEN on ch and expects it accepted without a reply.
func (h *harness) openPeer(ch uint32) {
	h.t.Helper()
	ev := h.recv(raw(tOpen, ch, openJSON("terminal", ulid)))
	if ev.Type != mux.EventOpened || ev.Channel != ch {
		h.t.Fatalf("OPEN %d: event %+v, want EventOpened", ch, ev)
	}
	h.wantNothing(fmt.Sprintf("accepted OPEN %d", ch))
}

// openOwn opens this side's next channel and drains its OPEN.
func (h *harness) openOwn() uint32 {
	h.t.Helper()
	ch, err := h.m.Open("terminal", ulid)
	if err != nil {
		h.t.Fatalf("Open: %v", err)
	}
	fs := h.drain()
	if len(fs) != 1 || fs[0].Type != frame.TypeOpen || fs[0].Channel != ch {
		h.t.Fatalf("Open: want one OPEN on %d, got %s", ch, describe(fs))
	}
	return ch
}

// fill feeds n bytes of DATA on ch in frames of at most 65,514 bytes, each accepted.
func (h *harness) fill(ch uint32, n int) {
	h.t.Helper()
	for n > 0 {
		k := min(n, maxPayload)
		ev := h.recv(raw(tData, ch, counting(k)))
		if ev.Type != mux.EventData || ev.Channel != ch || len(ev.Payload) != k {
			h.t.Fatalf("DATA %d bytes on %d: event type %d channel %d len %d, want EventData", k, ch, ev.Type, ev.Channel, len(ev.Payload))
		}
		n -= k
	}
	h.wantNothing(fmt.Sprintf("DATA within credit on %d", ch))
}

// dataOut returns the DATA bytes sent on ch, in order, and fails on oversize frames.
func dataOut(t *testing.T, fs []frame.Frame, ch uint32) []byte {
	t.Helper()
	var b []byte
	for _, f := range fs {
		if f.Channel == ch && f.Type == frame.TypeData {
			if len(f.Payload) == 0 || len(f.Payload) > maxPayload {
				t.Fatalf("DATA frame of %d bytes on %d", len(f.Payload), ch)
			}
			b = append(b, f.Payload...)
		}
	}
	return b
}

// onChannel keeps the frames of ch, in order.
func onChannel(fs []frame.Frame, ch uint32) []frame.Frame {
	var out []frame.Frame
	for _, f := range fs {
		if f.Channel == ch {
			out = append(out, f)
		}
	}
	return out
}

func hasFrame(fs []frame.Frame, typ frame.Type, ch uint32) bool {
	for _, f := range fs {
		if f.Type == typ && f.Channel == ch {
			return true
		}
	}
	return false
}

// describe prints frame types, channels and lengths, never payload bytes.
func describe(fs []frame.Frame) string {
	var b bytes.Buffer
	b.WriteString("[")
	for i, f := range fs {
		if i > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "%d@%d(%dB)", f.Type, f.Channel, len(f.Payload))
	}
	b.WriteString("]")
	return b.String()
}
