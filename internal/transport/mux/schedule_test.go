package mux_test

// S16: send order (PROTOCOL 4.5: queued channel-0 frames first, then data channels
// round-robin, one frame at a time), the sender-side cap on DATA bytes below the socket
// (ECHO), the channel-0 queue bound, and receive credit raised only once the WINDOW has
// left (S10 deferred strictness gap).

import (
	"bytes"
	"testing"

	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

// next hands out one frame and reports it Sent at once, as an instant socket.
func (h *harness) next() (frame.Frame, bool) {
	f, ok := h.m.Next()
	if ok {
		h.m.Sent(f)
	}
	return f, ok
}

func isData(f frame.Frame, ch uint32) bool { return f.Type == frame.TypeData && f.Channel == ch }

func TestF02_B_channel0FirstThenRoundRobin(t *testing.T) {
	h := server(t)
	chans := []uint32{1, 3, 5}
	for _, ch := range chans {
		h.openPeer(ch)
	}
	const per = 100000
	for _, ch := range chans {
		h.send(ch, counting(per))
	}
	c1, c2 := []byte(`{"n":1}`), []byte(`{"n":2}`)
	h.send(0, c1)
	h.send(0, c2)
	fs := h.drain()
	if len(fs) < 2 || !isData(fs[0], 0) || !isData(fs[1], 0) || !bytes.Equal(fs[0].Payload, c1) || !bytes.Equal(fs[1].Payload, c2) {
		t.Fatalf("queued channel-0 frames must leave first and in order, got %s", describe(fs))
	}
	var seq []uint32
	count := map[uint32]int{}
	for _, f := range fs[2:] {
		if f.Type != frame.TypeData || f.Channel == 0 {
			t.Fatalf("unexpected frame among the data: %s", describe([]frame.Frame{f}))
		}
		seq = append(seq, f.Channel)
		count[f.Channel]++
	}
	for _, ch := range chans {
		if got := len(dataOut(t, fs, ch)); got != per {
			t.Fatalf("channel %d sent %d bytes, want %d", ch, got, per)
		}
	}
	rounds := min(count[1], count[3], count[5])
	if rounds < 2 {
		t.Fatalf("want at least two rounds, got %d frames per channel", rounds)
	}
	first := seq[:3]
	for r := 0; r < rounds; r++ {
		block := seq[3*r : 3*r+3]
		seen := map[uint32]bool{}
		for i, ch := range block {
			seen[ch] = true
			if ch != first[i] {
				t.Fatalf("round %d sends %v, want the same cyclic order %v (full order %v)", r, block, first, seq)
			}
		}
		if len(seen) != 3 {
			t.Fatalf("round %d sends %v: each data channel with data sends one frame per round", r, block)
		}
	}

	// A channel-0 frame queued while data flows goes out before the next data frame.
	for _, ch := range chans {
		h.send(ch, counting(per))
	}
	for range 4 {
		if _, ok := h.next(); !ok {
			t.Fatalf("data ran dry early")
		}
	}
	h.send(0, c1)
	if f, ok := h.next(); !ok || !isData(f, 0) {
		t.Fatalf("channel-0 frame queued mid-stream: next frame %s, want it first", describe([]frame.Frame{f}))
	}
	h.drain()
}

// The one-bulk-frame-ahead bound: a terminal byte waits behind at most one bulk frame,
// and that frame is no larger than the in-flight cap.
func TestF02_B_terminalWaitsAtMostOneBulkFrame(t *testing.T) {
	for trial := range 20 { // map order must not matter
		h := server(t)
		h.openPeer(1) // terminal
		h.openPeer(3) // bulk
		h.send(3, counting(200000))
		for range 3 {
			f, ok := h.next()
			if !ok || !isData(f, 3) {
				t.Fatalf("bulk did not flow")
			}
			if len(f.Payload) > mux.InFlightCap {
				t.Fatalf("bulk DATA frame of %d bytes, above the in-flight cap %d", len(f.Payload), mux.InFlightCap)
			}
		}
		h.send(1, []byte("k"))
		bulk := 0
		for {
			f, ok := h.next()
			if !ok {
				t.Fatalf("trial %d: terminal DATA never left", trial)
			}
			if isData(f, 1) {
				break
			}
			if isData(f, 3) {
				bulk++
				if len(f.Payload) > mux.InFlightCap {
					t.Fatalf("bulk DATA frame of %d bytes, above the in-flight cap %d", len(f.Payload), mux.InFlightCap)
				}
			}
		}
		if bulk > 1 {
			t.Fatalf("trial %d: terminal DATA waited behind %d bulk frames, want at most 1", trial, bulk)
		}
	}
}

func TestF02_B_inFlightDataCappedUntilSent(t *testing.T) {
	if mux.InFlightCap <= 0 || mux.InFlightCap >= initialCredit {
		t.Fatalf("InFlightCap %d must be positive and below the %d credit", mux.InFlightCap, initialCredit)
	}
	h := server(t)
	h.openPeer(1)
	h.openPeer(3)
	h.send(1, counting(initialCredit))
	h.send(3, counting(initialCredit))
	sent := map[uint32]int{}
	var held []frame.Frame
	out := 0
	for {
		f, ok := h.m.Next()
		if !ok {
			break
		}
		if f.Type != frame.TypeData {
			t.Fatalf("unexpected %s", describe([]frame.Frame{f}))
		}
		held = append(held, f)
		out += len(f.Payload)
		sent[f.Channel] += len(f.Payload)
		if out > mux.InFlightCap {
			t.Fatalf("%d DATA bytes handed out without Sent, above the cap %d (connection-wide)", out, mux.InFlightCap)
		}
	}
	if out == 0 {
		t.Fatalf("no DATA handed out with an empty socket")
	}

	// Channel-0 frames and WINDOWs are not gated by the cap.
	h.send(0, []byte(`{}`))
	if f, ok := h.m.Next(); !ok || !isData(f, 0) {
		t.Fatalf("channel-0 frame with the socket full: got %s ok=%v", describe([]frame.Frame{f}), ok)
	}
	h.recv(raw(tData, 1, counting(maxPayload)))
	h.recv(raw(tData, 1, counting(windowStep-maxPayload)))
	h.consumed(1, windowStep)
	if f, ok := h.m.Next(); !ok || f.Type != frame.TypeWindow || f.Channel != 1 {
		t.Fatalf("WINDOW with the socket full: got %s ok=%v", describe([]frame.Frame{f}), ok)
	}
	if f, ok := h.m.Next(); ok {
		t.Fatalf("frame beyond the cap before any Sent: %s", describe([]frame.Frame{f}))
	}

	// Sent makes room; with an instant socket the whole credit flows in capped frames.
	for _, f := range held {
		h.m.Sent(f)
	}
	for _, f := range h.drain() {
		if f.Type != frame.TypeData {
			continue
		}
		if len(f.Payload) > mux.InFlightCap {
			t.Fatalf("DATA frame of %d bytes, above the cap %d", len(f.Payload), mux.InFlightCap)
		}
		sent[f.Channel] += len(f.Payload)
	}
	for _, ch := range []uint32{1, 3} {
		if sent[ch] != initialCredit {
			t.Fatalf("channel %d sent %d bytes, want the full credit %d", ch, sent[ch], initialCredit)
		}
	}
}

// DATA of a channel reset while its bytes sat below the socket still frees room once Sent.
func TestF02_B_inFlightSentForResetChannelFreesRoom(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.openPeer(3)
	h.send(1, counting(initialCredit))
	var held []frame.Frame
	for {
		f, ok := h.m.Next()
		if !ok {
			break
		}
		held = append(held, f)
	}
	if len(held) == 0 {
		t.Fatalf("no DATA handed out")
	}
	if err := h.m.Reset(1); err != nil {
		t.Fatal(err)
	}
	h.send(3, counting(1000))
	for _, f := range held {
		h.m.Sent(f)
	}
	fs := h.drain()
	if !hasFrame(fs, frame.TypeReset, 1) {
		t.Fatalf("want RESET on 1, got %s", describe(fs))
	}
	if got := dataOut(t, fs, 3); !bytes.Equal(got, counting(1000)) {
		t.Fatalf("channel 3 sent %d of 1000 bytes after the reset channel's bytes were Sent", len(got))
	}
}

func TestF02_B_channel0QueueBounded(t *testing.T) {
	if mux.ControlQueueCap < maxPayload {
		t.Fatalf("ControlQueueCap %d must admit one full control message of %d bytes", mux.ControlQueueCap, maxPayload)
	}
	h := server(t)
	var queued [][]byte
	total := 0
	for {
		msg := counting(maxPayload)
		msg[0], msg[1] = byte(len(queued)), byte(len(queued)>>8)
		if err := h.m.Send(0, msg); err != nil {
			break
		}
		queued = append(queued, msg)
		total += len(msg)
		if total > mux.ControlQueueCap {
			t.Fatalf("channel-0 queue accepted %d bytes, above ControlQueueCap %d", total, mux.ControlQueueCap)
		}
	}
	fs := h.drain()
	if len(fs) != len(queued) {
		t.Fatalf("queued %d control messages, %d left", len(queued), len(fs))
	}
	for i, f := range fs {
		if !isData(f, 0) || !bytes.Equal(f.Payload, queued[i]) {
			t.Fatalf("control message %d dropped, altered or out of order", i)
		}
	}
	if err := h.m.Send(0, []byte(`{}`)); err != nil {
		t.Fatalf("Send on channel 0 after the queue drained: %v", err)
	}
}

func TestF02_B_recvCreditRaisedWhenWindowLeavesNotWhenQueued(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.fill(1, initialCredit)
	h.consumed(1, windowStep) // WINDOW queued, not yet handed out by Next
	if ev := h.recv(raw(tData, 1, []byte{0})); ev.Type != mux.EventEnded {
		t.Fatalf("DATA before the WINDOW left: event type %d, want EventEnded (credit is 0)", ev.Type)
	}
	if fs := h.drain(); !hasFrame(fs, frame.TypeReset, 1) {
		t.Fatalf("want RESET on 1, got %s", describe(fs))
	}

	h.openPeer(3)
	h.fill(3, initialCredit)
	h.consumed(3, windowStep)
	h.wantWindow(3, "030000000300010000")
	h.fill(3, windowStep) // the WINDOW has left: its grant is usable
}
