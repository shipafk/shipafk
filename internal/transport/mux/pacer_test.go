package mux

// Unit tests of the S65c controller (pacer.go) on explicit times: no clock is read.

import (
	"testing"
	"time"
)

var t0 = time.Unix(1_000_000, 0)

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

func TestS65c_rttMinFilterAndExpiry(t *testing.T) {
	p := newPacer()
	p.rttSample(t0, ms(30), initialCredit)
	p.rttSample(t0.Add(ms(250)), ms(20), initialCredit)
	p.rttSample(t0.Add(ms(500)), ms(40), initialCredit)
	if p.minRTT != ms(20) {
		t.Fatalf("minRTT = %v, want 20ms", p.minRTT)
	}
	// 10 s after the 20 ms sample it has expired; the 40 ms one too by 10.5 s.
	p.rttSample(t0.Add(ms(10_250)), ms(35), initialCredit)
	if p.minRTT != ms(35) {
		t.Fatalf("minRTT after expiry = %v, want 35ms", p.minRTT)
	}
}

func TestS65c_rttRingBounded(t *testing.T) {
	p := newPacer()
	for i := range 3 * rttRing {
		p.rttSample(t0.Add(time.Duration(i)*ms(250)), ms(50+i), initialCredit)
	}
	// Only samples younger than 10 s count: the newest 40 of 192.
	if want := ms(50 + 3*rttRing - 40); p.minRTT != want {
		t.Fatalf("minRTT = %v, want %v", p.minRTT, want)
	}
}

func TestS65c_pongMatchesOldestPingAndClamps(t *testing.T) {
	p := newPacer()
	p.ponged(t0, initialCredit) // a PONG for no PING
	if p.rttN != 0 || p.minRTT != 0 {
		t.Fatalf("a PONG for no PING made a sample: n %d min %v", p.rttN, p.minRTT)
	}
	p.pinged(t0)
	p.pinged(t0.Add(ms(5)))
	p.ponged(t0.Add(ms(30)), initialCredit)
	if p.minRTT != ms(30) {
		t.Fatalf("PONG matched to %v, want the oldest PING (30ms)", p.minRTT)
	}
	p.ponged(t0.Add(ms(5)), initialCredit) // zero round trip: clamped up
	if p.minRTT != rttMinSample {
		t.Fatalf("zero sample gave minRTT %v, want %v", p.minRTT, rttMinSample)
	}
	q := newPacer()
	q.pinged(t0)
	q.ponged(t0.Add(time.Hour), initialCredit)
	if q.minRTT != rttMaxSample {
		t.Fatalf("absurd sample gave minRTT %v, want %v", q.minRTT, rttMaxSample)
	}
	for range 3 * pingRing { // bounded: the oldest send times are forgotten
		q.pinged(t0)
	}
	if q.pingN != pingRing {
		t.Fatalf("unanswered PINGs kept %d, want %d", q.pingN, pingRing)
	}
}

func TestS65c_rateMaxFilterAndIdleIntervals(t *testing.T) {
	p := newPacer()
	p.startup = false
	p.returned(t0, 0, 0, initialCredit) // nothing outstanding: no interval starts
	if !p.ivStart.IsZero() {
		t.Fatal("an interval started with nothing outstanding")
	}
	p.returned(t0, 0, 1, initialCredit) // starts the interval
	p.returned(t0.Add(ms(250)), 250_000, 1, initialCredit)
	if p.rateMax != 1_000_000 {
		t.Fatalf("rateMax = %v B/s, want 1e6", p.rateMax)
	}
	at := t0.Add(ms(250))
	for i := range rateIntervals {
		at = at.Add(ms(250))
		p.returned(at, 125_000, 1, initialCredit) // 500 kB/s
		if i < rateIntervals-1 && p.rateMax != 1_000_000 {
			t.Fatalf("interval %d: the 1e6 maximum left the window early (%v)", i, p.rateMax)
		}
	}
	if p.rateMax != 500_000 {
		t.Fatalf("rateMax after 10 newer intervals = %v, want 5e5", p.rateMax)
	}
	// An interval that ends with outstanding zero starts no new one.
	p.returned(at.Add(ms(250)), 1000, 0, initialCredit)
	if !p.ivStart.IsZero() {
		t.Fatal("an interval runs with nothing outstanding")
	}
	// An interval lasts at least 4 x minRTT.
	p.minRTT = ms(100)
	p.returned(at.Add(ms(300)), 0, 1, initialCredit)
	n := p.rateN
	p.returned(at.Add(ms(600)), 1000, 1, initialCredit)
	if p.rateN != n {
		t.Fatal("a 300 ms interval closed though 4 x minRTT is 400 ms")
	}
}

func TestS65c_limitFormulaAndClamps(t *testing.T) {
	p := newPacer()
	if got := p.target(initialCredit); got != pacerInitial {
		t.Fatalf("limit without estimates = %d, want %d", got, pacerInitial)
	}
	p.minRTT, p.rateMax = ms(10), 12_500_000 // 100 Mbit/s, 10 ms
	if got, want := p.target(4*initialCredit), int(12_500_000*0.050); got != want {
		t.Fatalf("limit = %d, want rate x (minRTT + 40ms) = %d", got, want)
	}
	p.minRTT, p.rateMax = ms(25), 1_250_000 // 10 Mbit/s, 25 ms: one BDP plus one WINDOW step
	if got, want := p.target(initialCredit), 31_250+windowStep; got != want {
		t.Fatalf("limit = %d, want rate x minRTT + windowStep = %d", got, want)
	}
	p.rateMax = 1 // tiny rate: never below the floor nor one WINDOW step
	if got := p.target(initialCredit); got < pacerFloor || got < windowStep {
		t.Fatalf("limit = %d, below the floor %d or the WINDOW step %d", got, pacerFloor, windowStep)
	}
	p.rateMax = 1e12 // absurd rate: the credit window
	if got := p.target(2 * initialCredit); got != 2*initialCredit {
		t.Fatalf("limit = %d, want credit window %d", got, 2*initialCredit)
	}
}

func TestS65c_startupGrowsWhileCappedAndRateRises(t *testing.T) {
	p := newPacer()
	p.minRTT = ms(100)
	p.step(1e6, initialCredit) // not capped: no growth
	if p.limit != pacerInitial || !p.startup {
		t.Fatalf("uncapped round trip: limit %d startup %v", p.limit, p.startup)
	}
	want := pacerInitial
	for _, rate := range []float64{1e6, 1.2e6, 1.5e6} {
		p.capped = true
		p.step(rate, initialCredit)
		want += want / 4
		if p.limit != want || !p.startup {
			t.Fatalf("rate %v: limit %d startup %v, want %d in startup", rate, p.limit, p.startup, want)
		}
	}
	for i := range 3 { // three capped round trips at a flat rate: the pipe is full
		p.capped = true
		p.step(1.6e6, initialCredit)
		if (i < 2) != p.startup || (i < 2 && p.limit != want) {
			t.Fatalf("flat round trip %d: startup %v limit %d", i, p.startup, p.limit)
		}
	}
	if p.rateMax != 1.5e6 || p.limit != p.target(initialCredit) {
		t.Fatalf("after startup: rateMax %v limit %d, want the best rate 1.5e6 and the formula %d", p.rateMax, p.limit, p.target(initialCredit))
	}

	q := newPacer()
	q.minRTT = ms(1)
	rate := 1e6
	for range 20 {
		q.capped = true
		rate *= 2
		q.step(rate, initialCredit)
	}
	if q.startup || q.limit != initialCredit {
		t.Fatalf("growth must stop at the credit window: startup %v limit %d", q.startup, q.limit)
	}
}

// Startup round trips are spans of minRTT measured on returns.
func TestS65c_startupRoundTripsFromReturns(t *testing.T) {
	p := newPacer()
	p.returned(t0, 1000, 1, initialCredit) // no minRTT yet: no round trip
	if !p.rtStart.IsZero() {
		t.Fatal("a startup round trip began before minRTT is known")
	}
	p.minRTT = ms(10)
	at := t0
	for i := range 8 {
		p.capped = true
		at = at.Add(ms(10))
		p.returned(at, (i+1)*20_000, 1, initialCredit)
	}
	if p.limit <= pacerInitial {
		t.Fatalf("limit %d did not grow over 8 capped round trips with a rising rate", p.limit)
	}
}

func TestS65c_probePacing(t *testing.T) {
	p := newPacer()
	if p.probeDue(t0, 1<<20) {
		t.Fatal("probe due though no DATA was handed out since the last probe")
	}
	p.sinceProbe = InFlightCap
	if p.probeDue(t0, 0) {
		t.Fatal("probe due with nothing outstanding")
	}
	if !p.probeDue(t0, 1) {
		t.Fatal("probe not due during a transfer")
	}
	p.probed(t0)
	p.sinceProbe = InFlightCap
	if p.probeDue(t0.Add(time.Second), 1) {
		t.Fatal("a second probe while one is unanswered")
	}
	p.ponged(t0.Add(ms(10)), initialCredit)
	if p.probeDue(t0.Add(ms(249)), 1) || !p.probeDue(t0.Add(ms(250)), 1) {
		t.Fatal("probes must be at least 250 ms apart and due after that")
	}
}

func TestS65c_outstandingReleasedByWindowAndChannelEnd(t *testing.T) {
	drain := func(m *Mux) {
		for f, ok := m.Next(); ok; f, ok = m.Next() {
			m.Sent(f)
		}
	}
	reset := func(ch uint32) []byte { return []byte{0x05, 0, 0, 0, byte(ch)} }
	for name, end := range map[string]func(m *Mux, ch uint32) error{
		"Reset":      func(m *Mux, ch uint32) error { return m.Reset(ch) },
		"peer RESET": func(m *Mux, ch uint32) error { _, err := m.Receive(reset(ch)); return err },
		"own CLOSE":  func(m *Mux, ch uint32) error { return m.Close(ch) },
	} {
		m := New(Config{Side: Server, Pacer: true})
		ch, err := m.Open("download", "d_01JABCDEFGHJKMNPQRSTVWXYZ0")
		if err != nil {
			t.Fatal(err)
		}
		other, _ := m.Open("download", "d_01JABCDEFGHJKMNPQRSTVWXYZ1")
		if err := m.Send(ch, make([]byte, 40_000)); err != nil {
			t.Fatal(err)
		}
		if err := m.Send(other, make([]byte, 30_000)); err != nil {
			t.Fatal(err)
		}
		drain(m)
		if m.pending != 70_000 {
			t.Fatalf("%s: outstanding %d, want 70000", name, m.pending)
		}
		if _, err := m.Receive([]byte{0x03, 0, 0, 0, byte(other), 0, 0, 0x27, 0x10}); err != nil { // WINDOW 10,000
			t.Fatal(err)
		}
		if m.pending != 60_000 {
			t.Fatalf("%s: outstanding %d after a WINDOW of 10000, want 60000", name, m.pending)
		}
		if err := end(m, ch); err != nil {
			t.Fatal(err)
		}
		drain(m)
		if m.pending != 20_000 {
			t.Fatalf("%s: outstanding %d after the channel ended, want the other's 20000", name, m.pending)
		}
	}
}
