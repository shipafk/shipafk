package mux_test

// S65c: the adaptive outstanding-DATA cap seen through the Mux API.

import (
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/testkit/linkemu"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

const (
	targetQueue  = 40 * time.Millisecond // pacer.go
	pacerInitial = 64 << 10              // pacer.go
)

func paced(t *testing.T) *harness {
	t.Helper()
	sec := testkit.NewSecrets()
	capt := sec.NewCapture()
	h := &harness{t: t, sec: sec, log: capt}
	h.m = mux.New(mux.Config{Side: mux.Server, Grants: allowAll{}, Logger: capt.Logger(), Pacer: true})
	t.Cleanup(func() { capt.AssertNoSecrets(t) })
	return h
}

func TestS65c_capGatesOnlyDataAndSparesTheTerminal(t *testing.T) {
	h := paced(t)
	h.openPeer(1)                       // terminal
	for _, ch := range []uint32{3, 5} { // 3 is the bulk, 5 is closed below
		if ev := h.recv(raw(tOpen, ch, openJSON("download", "d_"+ulid))); ev.Type != mux.EventOpened {
			t.Fatalf("OPEN download %d: event %+v", ch, ev)
		}
	}
	if err := h.m.Send(3, counting(1<<20)); err != nil {
		t.Fatal(err)
	}
	if got := len(dataOut(t, h.drain(), 3)); got != pacerInitial {
		t.Fatalf("bulk sent %d bytes before the cap, want the initial limit %d", got, pacerInitial)
	}
	// Capped now: WINDOW, CLOSE, RESET, channel-0 DATA and the terminal still go out.
	h.fill(3, windowStep)
	if err := h.m.Consumed(3, windowStep); err != nil {
		t.Fatal(err)
	}
	if err := h.m.Send(0, []byte(`{"jsonrpc":"2.0","method":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if err := h.m.Close(5); err != nil {
		t.Fatal(err)
	}
	ch, err := h.m.Open("terminal", ulid)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.m.Reset(ch); err != nil {
		t.Fatal(err)
	}
	fs := h.drain()
	for _, w := range []struct {
		typ frame.Type
		ch  uint32
	}{{frame.TypeWindow, 3}, {frame.TypeData, 0}, {frame.TypeClose, 5}, {frame.TypeReset, ch}} {
		if !hasFrame(fs, w.typ, w.ch) {
			t.Fatalf("capped: frame type %d on %d missing from %s", w.typ, w.ch, describe(fs))
		}
	}
	if hasFrame(fs, frame.TypeData, 3) {
		t.Fatalf("capped: bulk DATA went out: %s", describe(fs))
	}
	// A terminal trickle is never starved while the bulk stays capped.
	for i := range 200 {
		if err := h.m.Send(1, []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
		fs := h.drain()
		if len(dataOut(t, fs, 1)) != 1 || hasFrame(fs, frame.TypeData, 3) {
			t.Fatalf("keystroke %d: %s, want exactly the terminal's DATA", i, describe(fs))
		}
	}
	// A returned WINDOW lets the bulk go on.
	h.recv(raw(tWindow, 3, u32(windowStep)))
	if got := len(dataOut(t, h.drain(), 3)); got == 0 {
		t.Fatal("bulk still capped after its credit came back")
	}
}

// Probes are PINGs on channel 0, sent only while DATA flows, at most 4 per second and one
// at a time; an idle mux sends none.
func TestS65c_probesOnlyDuringTransferAtMost4PerSecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := paced(t)
		if ev := h.recv(raw(tOpen, 1, openJSON("download", "d_"+ulid))); ev.Type != mux.EventOpened {
			t.Fatalf("OPEN download: event %+v", ev)
		}
		if err := h.m.Send(1, counting(64<<20)); err != nil {
			t.Fatal(err)
		}
		pings, owed := 0, 0
		step := func(transfer bool) {
			time.Sleep(10 * time.Millisecond)
			for range owed {
				h.recv(raw(tPong, 0, nil))
			}
			owed = 0
			fs := h.drain()
			for _, f := range fs {
				if f.Type == frame.TypePing {
					if f.Channel != 0 || len(f.Payload) != 0 {
						t.Fatalf("probe %s is not an empty PING on channel 0", describe([]frame.Frame{f}))
					}
					pings++
					owed++
				}
			}
			if n := len(dataOut(t, fs, 1)); transfer && n > 0 {
				h.recv(raw(tWindow, 1, u32(uint32(n))))
			}
		}
		for range 300 { // 3 s of transfer
			step(true)
		}
		if pings < 8 || pings > 13 {
			t.Fatalf("%d probes in 3 s of transfer, want about 4 per second and never more", pings)
		}
		if err := h.m.Reset(1); err != nil {
			t.Fatal(err)
		}
		pings = 0
		for range 1000 { // 10 s idle, below the 20 s keepalive
			step(false)
		}
		if pings != 0 {
			t.Fatalf("%d probes while idle, want none", pings)
		}
	})
}

// profile is one emulated link. bloat reports each frame Sent as soon as it is written, as
// a socket whose kernel buffers absorb everything (D-63): then only the outstanding cap
// bounds the queue; otherwise Sent waits for serialisation as in the S16 pump.
type profile struct {
	bps   int64
	rtt   time.Duration
	bloat bool
}

func (pr profile) String() string {
	return fmt.Sprintf("%dMbit_%v_bloat%v", pr.bps/1_000_000, pr.rtt, pr.bloat)
}

func bloatWriteLoop(e *endpoint) {
	for !e.stopped() {
		e.mu.Lock()
		f, ok := e.m.Next()
		if ok {
			e.m.Sent(f)
		}
		e.mu.Unlock()
		if !ok {
			select {
			case <-e.wake:
			case <-e.stop:
			}
			continue
		}
		b, err := frame.Encode(f)
		if err != nil {
			e.t.Errorf("Next handed out a frame the codec refuses: %v", err)
			return
		}
		e.out.Write(append(b, make([]byte, wireOverhead)...))
	}
}

// TestS65c_profileTable: a 50 MiB download beside a terminal sending one small frame every
// 20 ms, the server paced. Per profile:
//
//	echo p95 <= RTT + targetQueue + 3 x frameTime, frameTime = one full DATA frame
//	            (InFlightCap + header + wire overhead) at the link rate;
//	goodput  >= 80% of min(link rate, 262,144 bytes of credit per RTT).
func TestS65c_profileTable(t *testing.T) {
	for _, pr := range []profile{
		{10_000_000, 25 * time.Millisecond, false},
		{2_000_000, 50 * time.Millisecond, false},
		{50_000_000, 100 * time.Millisecond, false},
		{100_000_000, 20 * time.Millisecond, false},
		{1_000_000_000, time.Millisecond, false},
		{10_000_000, 25 * time.Millisecond, true},
		{50_000_000, 100 * time.Millisecond, true},
		{100_000_000, 20 * time.Millisecond, true},
		{1_000_000_000, time.Millisecond, true},
	} {
		t.Run(pr.String(), func(t *testing.T) { runProfile(t, pr) })
	}
}

func runProfile(t *testing.T, pr profile) {
	synctest.Test(t, func(t *testing.T) {
		const size = 50 << 20
		p := newPair(t, linkemu.Config{BitsPerSecond: pr.bps, Delay: pr.rtt / 2})
		defer p.close()
		p.srv.m = mux.New(mux.Config{Side: mux.Server, Grants: allowAll{}, Logger: slog.New(slog.DiscardHandler), Pacer: true})

		data := counting(size)
		var dl, term uint32
		var got int
		var begin, end time.Time
		sent := map[byte]time.Time{}
		var lat []time.Duration
		done := make(chan struct{})
		p.srv.on = func(ev mux.Event) {
			switch ev.Type {
			case mux.EventOpened:
				if ev.Kind == "download" {
					begin = time.Now()
					if err := p.srv.m.Send(ev.Channel, data); err != nil {
						t.Errorf("bulk Send: %v", err)
					}
				}
			case mux.EventData: // the terminal: echo
				if err := p.srv.m.Consumed(ev.Channel, len(ev.Payload)); err != nil {
					t.Errorf("server Consumed: %v", err)
				}
				if err := p.srv.m.Send(ev.Channel, ev.Payload); err != nil {
					t.Errorf("echo Send: %v", err)
				}
			}
		}
		p.app.on = func(ev mux.Event) {
			if ev.Type != mux.EventData {
				return
			}
			if err := p.app.m.Consumed(ev.Channel, len(ev.Payload)); err != nil {
				t.Errorf("app Consumed: %v", err)
			}
			switch ev.Channel {
			case dl:
				got += len(ev.Payload)
				if got == size {
					end = time.Now()
					close(done)
				}
			case term:
				for _, b := range ev.Payload {
					if s, ok := sent[b]; ok && end.IsZero() {
						lat = append(lat, time.Since(s))
						delete(sent, b)
					}
				}
			}
		}
		for _, e := range []*endpoint{p.app, p.srv} {
			if e == p.srv && pr.bloat {
				go bloatWriteLoop(e)
			} else {
				go e.writeLoop()
			}
			go e.readLoop()
		}
		p.app.do(func(m *mux.Mux) {
			var err error
			if term, err = m.Open("terminal", ulid); err != nil {
				t.Errorf("Open terminal: %v", err)
			}
			if dl, err = m.Open("download", "d_"+ulid); err != nil {
				t.Errorf("Open download: %v", err)
			}
		})
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-done:
			case <-tick.C:
				p.app.do(func(m *mux.Mux) {
					sent[byte(i)] = time.Now()
					if err := m.Send(term, []byte{byte(i)}); err != nil {
						t.Errorf("keystroke Send: %v", err)
					}
				})
				continue
			case <-time.After(10 * time.Minute):
				t.Fatalf("download incomplete: %d of %d bytes", got, size)
			}
			break
		}
		p.app.mu.Lock()
		defer p.app.mu.Unlock()
		p.srv.mu.Lock()
		b := begin
		p.srv.mu.Unlock()

		frameTime := time.Duration((mux.InFlightCap + frame.HeaderLen + wireOverhead) * 8 * int64(time.Second) / pr.bps)
		echoMax := pr.rtt + targetQueue + 3*frameTime
		ceiling := min(float64(pr.bps), float64(initialCredit)*8/pr.rtt.Seconds())
		goodput := float64(size) * 8 / end.Sub(b).Seconds()
		s := slices.Sorted(slices.Values(lat))
		if len(s) == 0 {
			t.Fatal("no echo sample during the download")
		}
		v := p95(s)
		t.Logf("%v: echo p95 %v median %v max %v over %d samples (limit %v = RTT %v + %v + 3 x %v); goodput %.2f Mbit/s of ceiling %.2f (%.0f%%)",
			pr, v, s[len(s)/2], s[len(s)-1], len(s), echoMax, pr.rtt, targetQueue, frameTime, goodput/1e6, ceiling/1e6, 100*goodput/ceiling)
		if v > echoMax {
			t.Errorf("echo p95 %v, want at most %v", v, echoMax)
		}
		if goodput < 0.8*ceiling {
			t.Errorf("goodput %.2f Mbit/s, want at least 80%% of %.2f", goodput/1e6, ceiling/1e6)
		}
	})
}
