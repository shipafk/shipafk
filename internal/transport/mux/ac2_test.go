package mux_test

// F-02 AC2, early synthetic leg (S65 closes it end to end): a 50 MiB download and a
// terminal share one mux on an emulated 10 Mbit/s link, on synctest fake time. Without
// the in-flight cap a full 262,144-byte window queues about 210 ms ahead of an echo
// (ECHO), so the 150 ms p95 target is the check that flow control works.

import (
	"hash/crc32"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shipafk/shipafk/internal/testkit/linkemu"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

func p95(d []time.Duration) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[(95*len(s)+99)/100-1] // nearest rank
}

func waitN(t *testing.T, c <-chan struct{}, n int, what string) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-c:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: %d of %d arrived within 10 s", what, i, n)
		}
	}
}

func TestF02_A2_syntheticEchoUnder150msP95DuringBulk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			bulkSize = 50 << 20
			samples  = 200
			gap      = 50 * time.Millisecond
			target   = 150 * time.Millisecond
		)
		p := newPair(t, linkemu.Config{BitsPerSecond: 10_000_000, Delay: 10 * time.Millisecond})
		defer p.close()

		bulk := counting(bulkSize)
		wantSum := crc32.ChecksumIEEE(bulk)
		opened := make(chan struct{}, 2)
		echoes := make(chan byte, samples)
		bulkDone := make(chan struct{})
		var srvTerm, term, dl uint32
		var got int
		var sum uint32

		p.srv.on = func(ev mux.Event) {
			m := p.srv.m
			switch ev.Type {
			case mux.EventOpened:
				opened <- struct{}{}
				switch ev.Kind {
				case "terminal":
					srvTerm = ev.Channel
				case "download":
					if err := m.Send(ev.Channel, bulk); err != nil {
						t.Errorf("bulk Send: %v", err)
					}
				}
			case mux.EventData:
				if ev.Channel != srvTerm {
					t.Errorf("server: DATA on channel %d", ev.Channel)
					return
				}
				if err := m.Consumed(ev.Channel, len(ev.Payload)); err != nil {
					t.Errorf("server Consumed: %v", err)
				}
				if err := m.Send(ev.Channel, ev.Payload); err != nil { // the echo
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
				sum = crc32.Update(sum, crc32.IEEETable, ev.Payload)
				got += len(ev.Payload)
				if got == bulkSize {
					close(bulkDone)
				}
			case term:
				for _, b := range ev.Payload {
					echoes <- b
				}
			}
		}

		p.start()
		p.app.do(func(m *mux.Mux) {
			var err error
			if term, err = m.Open("terminal", ulid); err != nil {
				t.Errorf("Open terminal: %v", err)
			}
			if dl, err = m.Open("download", "d_"+ulid); err != nil {
				t.Errorf("Open download: %v", err)
			}
		})
		waitN(t, opened, 2, "OPENs at the server")
		time.Sleep(time.Second) // the download fills its window first

		var lat []time.Duration
		late := 0
		for i := 0; i < samples; i++ {
			time.Sleep(gap)
			start := time.Now()
			p.app.do(func(m *mux.Mux) {
				if err := m.Send(term, []byte{byte(i)}); err != nil {
					t.Errorf("keystroke Send: %v", err)
				}
			})
			select {
			case b := <-echoes:
				if b != byte(i) {
					t.Fatalf("echo %d came back as %d", i, b)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("echo %d: no reply within 10 s", i)
			}
			lat = append(lat, time.Since(start))
			select {
			case <-bulkDone:
				late++
			default:
			}
		}
		v := p95(lat)
		t.Logf("terminal echo p95 = %v over %d samples during a 50 MiB download on an emulated 10 Mbit/s link (target under %v)", v, len(lat), target)
		if late > 0 {
			t.Errorf("%d of %d echo samples ended after the download finished; every sample must overlap it", late, samples)
		}
		if v >= target {
			t.Errorf("terminal echo p95 = %v, want under %v", v, target)
		}

		select {
		case <-bulkDone:
		case <-time.After(5 * time.Minute):
			t.Fatalf("the 50 MiB download did not complete")
		}
		p.app.mu.Lock()
		g, s := got, sum
		p.app.mu.Unlock()
		if g != bulkSize || s != wantSum {
			t.Fatalf("download delivered %d bytes (checksum match %v), want %d intact", g, s == wantSum, bulkSize)
		}
	})
}

// The cap bounds bytes below the socket, not bytes in the network: on a 100 Mbit/s link
// with a 10 ms round trip the bandwidth-delay product (125,000 bytes) is far above the
// in-flight cap and within the 262,144-byte credit, so goodput must reach 80% of the link.
func TestF02_B_fastLinkThroughputAtLeast80Percent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			size = 16 << 20
			bps  = 100_000_000
		)
		p := newPair(t, linkemu.Config{BitsPerSecond: bps, Delay: 5 * time.Millisecond})
		defer p.close()

		data := counting(size)
		var dl uint32
		var got int
		var begin, end time.Time
		done := make(chan struct{})
		p.srv.on = func(ev mux.Event) {
			if ev.Type == mux.EventOpened {
				begin = time.Now()
				if err := p.srv.m.Send(ev.Channel, data); err != nil {
					t.Errorf("bulk Send: %v", err)
				}
			}
		}
		p.app.on = func(ev mux.Event) {
			if ev.Type != mux.EventData || ev.Channel != dl {
				return
			}
			if err := p.app.m.Consumed(ev.Channel, len(ev.Payload)); err != nil {
				t.Errorf("app Consumed: %v", err)
			}
			got += len(ev.Payload)
			if got == size {
				end = time.Now()
				close(done)
			}
		}
		p.start()
		p.app.do(func(m *mux.Mux) {
			var err error
			if dl, err = m.Open("download", "d_"+ulid); err != nil {
				t.Errorf("Open download: %v", err)
			}
		})
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Fatalf("16 MiB did not arrive within a minute")
		}
		p.srv.mu.Lock()
		b := begin
		p.srv.mu.Unlock()
		p.app.mu.Lock()
		e := end
		p.app.mu.Unlock()
		goodput := float64(size) * 8 / e.Sub(b).Seconds()
		t.Logf("goodput %.1f Mbit/s on a %d Mbit/s link with a 10 ms round trip (%.0f%%)", goodput/1e6, bps/1_000_000, 100*goodput/bps)
		if goodput < 0.8*bps {
			t.Errorf("goodput %.1f Mbit/s, want at least 80%% of %d Mbit/s", goodput/1e6, bps/1_000_000)
		}
	})
}
