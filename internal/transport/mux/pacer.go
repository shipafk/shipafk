package mux

// The adaptive outstanding-DATA cap of D-63 (S65c). OUTSTANDING is the DATA payload this
// side has sent minus the credit the peer has returned by WINDOW, over all channels. A
// receiver returns credit only after consuming (APPS-MUX-POLICY), so returns measure
// delivery, and capping OUTSTANDING bounds the bytes queued in every element of the path
// (socket buffers, a bloated router or emulator queue), which the in-flight cap below the
// socket cannot see. No wire change: the probes are ordinary channel-0 PINGs, which also
// count as keepalives, and the peers already answer them with a PONG at once.
//
// limit = clamp(rateMax x (minRTT + targetQueue), pacerFloor, credit window), where minRTT
// is a 10 s windowed minimum of PING/PONG round trips and rateMax a windowed maximum of the
// bytes returned per interval. The limit is also never below rateMax x minRTT + windowStep:
// the receiver holds up to one windowStep of consumed, unreturned credit (it returns per
// 65,536 bytes), which counts as outstanding but is not in the network, and without that
// step the pipe empties on every return and the measured rate, and with it the limit,
// spirals down. A small limit keeps the queue small, so the probes taken during a transfer
// see close to the propagation delay and minRTT corrects itself after a bufferbloated
// start; no BBR-style ProbeRTT phase is needed.

import "time"

const (
	targetQueue   = 40 * time.Millisecond  // queue delay accepted ahead of an interactive frame
	pacerFloor    = 32 << 10               // the limit never goes below this
	pacerInitial  = 64 << 10               // the limit before estimates exist
	probeEvery    = 250 * time.Millisecond // at most 4 probes per second
	rttWindow     = 10 * time.Second       // span of the minRTT filter
	rateIntervals = 10                     // span of the rateMax filter, in intervals
	rttMinSample  = 100 * time.Microsecond
	rttMaxSample  = 10 * time.Second
	pingRing      = 8  // unanswered PING send times kept; older ones are forgotten
	rttRing       = 64 // more than the probes of one rttWindow (40)
)

type rttSample struct {
	at  time.Time
	rtt time.Duration
}

// pacer holds the estimates and the limit. All methods take the time from the caller, so
// it is deterministic; fixed-size rings keep its memory bounded.
type pacer struct {
	limit   int
	startup bool
	capped  bool      // DATA was held back by the limit in the current round trip
	rtStart time.Time // start of the current startup round trip, zero before the first
	rtBytes int       // bytes returned in it
	best    float64   // highest round-trip delivery rate of startup, bytes per second
	flat    int       // capped round trips in a row without a rate increase

	pings      [pingRing]time.Time // send times of unanswered PINGs, oldest at pingHead
	pingHead   int
	pingN      int
	nextProbe  time.Time
	sinceProbe int // DATA bytes handed out since the last probe

	rtts   [rttRing]rttSample
	rttN   int // samples written in total; the ring holds the last rttRing
	minRTT time.Duration

	ivStart time.Time // zero when no rate interval runs
	ivBytes int
	rates   [rateIntervals]float64 // bytes per second
	rateN   int
	rateMax float64
}

func newPacer() *pacer { return &pacer{limit: pacerInitial, startup: true} }

// target is the formula limit for a credit window of credit bytes, or pacerInitial while an
// estimate is missing.
func (p *pacer) target(credit int) int {
	if p.minRTT <= 0 || p.rateMax <= 0 {
		return min(pacerInitial, credit)
	}
	l := max(p.rateMax*(p.minRTT+targetQueue).Seconds(), p.rateMax*p.minRTT.Seconds()+windowStep)
	return int(max(float64(pacerFloor), min(l, float64(credit))))
}

// pinged records a PING handed out at now.
func (p *pacer) pinged(now time.Time) {
	if p.pingN == pingRing {
		p.pingHead = (p.pingHead + 1) % pingRing
		p.pingN--
	}
	p.pings[(p.pingHead+p.pingN)%pingRing] = now
	p.pingN++
}

// probeDue reports whether a probe PING should go out at now: DATA is outstanding, at least
// one in-flight cap of DATA has been handed out since the last probe (none when idle), no
// PING is unanswered and probeEvery has passed.
func (p *pacer) probeDue(now time.Time, outstanding int) bool {
	return outstanding > 0 && p.sinceProbe >= InFlightCap && p.pingN == 0 && !now.Before(p.nextProbe)
}

func (p *pacer) probed(now time.Time) {
	p.pinged(now)
	p.sinceProbe = 0
	p.nextProbe = now.Add(probeEvery)
}

// ponged matches a PONG to the oldest unanswered PING and takes its round trip as a
// sample. A PONG for no PING is ignored.
func (p *pacer) ponged(now time.Time, credit int) {
	if p.pingN == 0 {
		return
	}
	sent := p.pings[p.pingHead]
	p.pingHead = (p.pingHead + 1) % pingRing
	p.pingN--
	p.rttSample(now, min(max(now.Sub(sent), rttMinSample), rttMaxSample), credit)
}

func (p *pacer) rttSample(now time.Time, rtt time.Duration, credit int) {
	p.rtts[p.rttN%rttRing] = rttSample{at: now, rtt: rtt}
	p.rttN++
	p.minRTT = 0
	for i := range min(p.rttN, rttRing) {
		s := p.rtts[i]
		if now.Sub(s.at) < rttWindow && (p.minRTT == 0 || s.rtt < p.minRTT) {
			p.minRTT = s.rtt
		}
	}
	if !p.startup {
		p.limit = p.target(credit)
	}
}

// step ends one startup round trip that delivered rate bytes per second. The limit grows by
// 25% while DATA was held back by it and the delivery rate still increases (by 10% over the
// best so far); three capped round trips without an increase mean the pipe is full. Startup
// ends then, or once the limit reaches the formula or the credit window, and its best rate
// becomes a rate sample so the formula has an estimate at once.
func (p *pacer) step(rate float64, credit int) {
	capped := p.capped
	p.capped = false
	switch {
	case p.limit >= credit || (p.rateMax > 0 && p.limit >= p.target(credit)):
	case !capped:
		return
	case rate > 1.1*p.best:
		p.best, p.flat = rate, 0
		p.limit = min(p.limit+p.limit/4, credit)
		return
	case p.flat < 2:
		p.flat++
		return
	}
	p.startup = false
	p.rateSample(p.best)
	p.limit = p.target(credit)
}

func (p *pacer) rateSample(r float64) {
	if r <= 0 {
		return
	}
	p.rates[p.rateN%rateIntervals] = r
	p.rateN++
	p.rateMax = 0
	for i := range min(p.rateN, rateIntervals) {
		p.rateMax = max(p.rateMax, p.rates[i])
	}
}

// returned accounts n bytes of credit returned at now, while outstanding bytes are still
// outstanding after it. Rate samples come from intervals of max(4 x minRTT, probeEvery)
// that began with DATA outstanding; an interval without returns gives no sample.
func (p *pacer) returned(now time.Time, n, outstanding, credit int) {
	if p.startup && p.minRTT > 0 { // startup round trips: one minRTT each
		if p.rtStart.IsZero() {
			p.rtStart, p.rtBytes = now, 0
		} else if p.rtBytes += n; now.Sub(p.rtStart) >= p.minRTT {
			p.step(float64(p.rtBytes)/now.Sub(p.rtStart).Seconds(), credit)
			p.rtStart, p.rtBytes = now, 0
		}
	}
	if p.ivStart.IsZero() {
		if outstanding > 0 {
			p.ivStart, p.ivBytes = now, 0
		}
		return
	}
	p.ivBytes += n
	el := now.Sub(p.ivStart)
	if el < max(4*p.minRTT, probeEvery) {
		return
	}
	p.rateSample(float64(p.ivBytes) / el.Seconds())
	p.ivStart, p.ivBytes = time.Time{}, 0
	if outstanding > 0 {
		p.ivStart = now
	}
	if !p.startup {
		p.limit = p.target(credit)
	}
}
