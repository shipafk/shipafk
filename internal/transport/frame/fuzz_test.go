package frame_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/transport/frame"
)

// FuzzFrames holds for any bytes: a frame that decodes encodes to the same bytes and its
// payload is a view of the input; anything else is a *FrameError naming the header's channel.
func FuzzFrames(f *testing.F) {
	for _, v := range loadVectors(f) {
		b := unhex(f, v.Name, v.BytesHex)
		f.Add(b)
		if len(b) > 0 {
			f.Add(b[:len(b)-1])
		}
		f.Add(append(bytes.Clone(b), 0))
	}
	f.Add([]byte{})
	f.Add(raw(0x02, 1, counting(frame.MaxPayload)))
	f.Add(raw(0x02, 1, counting(frame.MaxPayload+1)))

	f.Fuzz(func(t *testing.T, b []byte) {
		defer time.AfterFunc(30*time.Second, func() { panic("fuzz: the frame codec did not return") }).Stop()

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fr, err := frame.Decode(b)
		runtime.ReadMemStats(&after)
		// Decode copies no payload, so its own cost does not grow with the input.
		if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
			t.Errorf("Decode of %d bytes allocated %d bytes", len(b), got)
		}

		if err != nil {
			var fe *frame.FrameError
			if !errors.As(err, &fe) {
				t.Fatalf("Decode error is %T, want *frame.FrameError", err)
			}
			if fe.Action != frame.ActionReset && fe.Action != frame.ActionClose {
				t.Fatalf("unknown action %d", fe.Action)
			}
			var ch uint32
			if len(b) >= frame.HeaderLen {
				ch = binary.BigEndian.Uint32(b[1:frame.HeaderLen])
			}
			if fe.Channel != ch {
				t.Fatalf("error names channel %d, the header has %d", fe.Channel, ch)
			}
			return
		}
		if len(fr.Payload) != len(b)-frame.HeaderLen || len(fr.Payload) > frame.MaxPayload {
			t.Fatalf("%d input bytes gave %d payload bytes", len(b), len(fr.Payload))
		}
		if len(fr.Payload) > 0 && &fr.Payload[0] != &b[frame.HeaderLen] {
			t.Fatal("the payload is a copy, want a view of the input")
		}
		enc, err := frame.Encode(fr)
		if err != nil || !bytes.Equal(enc, b) {
			t.Fatalf("Encode(Decode(b)) did not return the %d input bytes (err %v)", len(b), err)
		}
	})
}
