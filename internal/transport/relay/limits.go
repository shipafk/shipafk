package relay

// The relay's limits (F-03, RELAY-FAIRUSE, RELAY-CONFIG): a sliding-window cap on connection
// attempts, per-server monthly byte counters and the throttle a server meets over its
// allowance. The relay counts message sizes and never looks at message bytes.

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
)

const (
	attemptLimit  = 20          // connection attempts per attempt window and key (SPEC F-03, PROTOCOL.md 10.2)
	attemptWindow = time.Minute // the sliding window of attemptLimit
	throttleBurst = 100 * time.Millisecond
	usageEvery    = 5 * time.Minute // a changed number is told at most this often (PROTOCOL.md 10.2)
	maxKeyServer  = 64              // a server_id in a limiter key is cut here; real ones are shorter

	statusRateLimited = websocket.StatusCode(4429) // PROTOCOL.md 10.2; 4403 is reserved and never sent (RELAY-FAIRUSE)
)

// Limits configures the relay's fair-use and rate limits (RELAY-FAIRUSE, RELAY-CONFIG).
// The zero value limits nothing except the 20 connection attempts per minute.
type Limits struct {
	// AllowanceBytes is the monthly relayed volume (both directions, binary message
	// payload bytes) after which a server's pipes are throttled until the month ends (UTC).
	// Zero means no allowance: never throttle.
	AllowanceBytes int64
	// ThrottleKbps is the rate, in kilobits (1000 bits) per second, shared by all pipes of
	// one server over its allowance. Used only when AllowanceBytes is above zero; zero
	// there means the allowance is counted but nothing is throttled.
	ThrottleKbps int
	// ClientIPHeader names the trusted proxy header that carries the client IP address.
	// Empty means the socket's peer address is used and every header is ignored.
	ClientIPHeader string
	// Usage keeps the monthly byte counts. Nil means in memory (a restart resets them);
	// a Reporter also reports them to the control plane.
	Usage Usage
	// Allowance is the monthly allowance of one server, with the meaning of
	// AllowanceBytes. Nil, or a false answer, means AllowanceBytes.
	Allowance func(serverID string) (int64, bool)
}

// Usage keeps per-server relayed byte counts by calendar month (UTC).
type Usage interface {
	// Add records n relayed bytes for serverID in the month containing at and returns
	// that month's total including n.
	Add(serverID string, at time.Time, n int64) int64
	// Total returns serverID's count for the month containing at.
	Total(serverID string, at time.Time) int64
}

// enforced reports whether bytes over an allowance are throttled.
func (l Limits) enforced(allowance int64) bool { return allowance > 0 && l.ThrottleKbps > 0 }

// allowance is the monthly allowance of serverID.
func (s *Server) allowance(serverID string) int64 {
	if s.lim.Allowance != nil {
		if a, ok := s.lim.Allowance(serverID); ok {
			return a
		}
	}
	return s.lim.AllowanceBytes
}

// MonthBytes returns the bytes relayed for serverID in the current month, both directions.
func (s *Server) MonthBytes(serverID string) int64 {
	return s.usage.Total(serverID, s.clk.Now())
}

// overAllowance reports whether serverID has used more than its monthly allowance.
func (s *Server) overAllowance(serverID string) bool {
	a := s.allowance(serverID)
	return s.lim.enforced(a) && s.usage.Total(serverID, s.clk.Now()) > a
}

// usageEvent is relay.usage (PROTOCOL.md section 10.2). No allowance means no limit.
type usageEvent struct {
	Event     string `json:"event"`
	Used      int64  `json:"used"`
	Allowance int64  `json:"allowance,omitempty"`
}

// usageNow is what c's daemon would be told now.
func (s *Server) usageNow(c *control, now time.Time) usageEvent {
	ev := usageEvent{Event: "usage", Used: s.usage.Total(c.serverID, now)}
	if a := s.allowance(c.serverID); s.lim.enforced(a) {
		ev.Allowance = a
	}
	return ev
}

// tellUsage sends relay.usage on c: once at once, then at most every usageEvery when a
// number changed, and at once when the allowance is crossed. It looks at every tick and
// every wake of c, until stop.
func (s *Server) tellUsage(c *control, tick clock.Ticker, stop <-chan struct{}) {
	defer tick.Stop()
	var sent usageEvent
	var sentAt time.Time
	toldOver := false
	for first := true; ; first = false {
		if !first {
			select {
			case <-stop:
				return
			case <-tick.C():
			case <-c.wake:
			}
		}
		now := s.clk.Now()
		ev := s.usageNow(c, now)
		over := ev.Allowance > 0 && ev.Used > ev.Allowance
		toldOver = toldOver && over // under it again (a new month, a larger plan): tell the next crossing
		if first || over && !toldOver || ev != sent && now.Sub(sentAt) >= usageEvery {
			if writeJSON(c.ws, ev) != nil {
				return // the socket is going; reading it sees that
			}
			sent, sentAt, toldOver = ev, now, over
		}
	}
}

// wakeUp makes tellUsage of c look now. It never waits.
func (c *control) wakeUp() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// memUsage is the default Usage: one count per server for the newest month seen. A restart
// resets it; the relay has no database of its own (SPEC F-03).
type memUsage struct {
	mu    sync.Mutex
	count map[string]monthCount
	swept int // the month of the last sweep
}

type monthCount struct {
	month int // year*12 + month, UTC
	n     int64
}

func newMemUsage() *memUsage { return &memUsage{count: map[string]monthCount{}} }

func monthOf(t time.Time) int {
	t = t.UTC()
	return t.Year()*12 + int(t.Month())
}

func (u *memUsage) Add(serverID string, at time.Time, n int64) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	m := monthOf(at)
	if m > u.swept { // a new month: forget servers that have not relayed since
		for id, c := range u.count {
			if c.month < m {
				delete(u.count, id)
			}
		}
		u.swept = m
	}
	c := u.count[serverID]
	if c.month != m {
		c = monthCount{month: m}
	}
	c.n += n
	u.count[serverID] = c
	return c.n
}

func (u *memUsage) Total(serverID string, at time.Time) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	if c := u.count[serverID]; c.month == monthOf(at) {
		return c.n
	}
	return 0
}

// limiter is a sliding-window log: at most attemptLimit events per attemptWindow per key.
type limiter struct {
	mu    sync.Mutex
	hits  map[string][]time.Time
	swept time.Time
}

func newLimiter() *limiter { return &limiter{hits: map[string][]time.Time{}} }

// live drops the events of key that left the window and returns the rest. The caller holds mu.
func (l *limiter) live(key string, now time.Time) []time.Time {
	if now.Sub(l.swept) >= attemptWindow { // once a window: forget idle keys
		for k := range l.hits {
			l.live1(k, now)
		}
		l.swept = now
	}
	return l.live1(key, now)
}

func (l *limiter) live1(key string, now time.Time) []time.Time {
	h := l.hits[key]
	i := 0
	for i < len(h) && now.Sub(h[i]) >= attemptWindow {
		i++
	}
	if i == len(h) {
		delete(l.hits, key)
		return nil
	}
	h = h[i:]
	l.hits[key] = h
	return h
}

// take records one event for key unless the window is full; it reports whether it did. A
// refused event is not recorded, so the window slides instead of staying shut.
func (l *limiter) take(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.live(key, now)
	if len(h) >= attemptLimit {
		return false
	}
	l.hits[key] = append(h, now)
	return true
}

// bucket paces the bytes of one server over its allowance (virtual scheduling: a token
// bucket whose debt is a time). All pipes and both directions of a server share one.
type bucket struct {
	mu  sync.Mutex
	tat time.Time // when the bytes reserved so far have drained at the throttle rate
}

// reserve books n bytes at bytesPerSec and returns how long the caller must wait before
// forwarding them. Idle time earns at most throttleBurst of credit.
func (b *bucket) reserve(now time.Time, n int, bytesPerSec int64) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if floor := now.Add(-throttleBurst); b.tat.Before(floor) {
		b.tat = floor
	}
	b.tat = b.tat.Add(time.Duration(int64(n) * int64(time.Second) / bytesPerSec))
	return max(b.tat.Sub(now), 0)
}

// clientAddr returns the address a connection attempt counts against: the last entry of the
// trusted header when one is configured and holds an address, else the socket's peer. IPv6
// addresses count as their /64. The zero Addr means none could be read.
func (s *Server) clientAddr(r *http.Request) netip.Addr {
	var a netip.Addr
	if h := s.lim.ClientIPHeader; h != "" {
		v := r.Header.Get(h)
		v = strings.TrimSpace(v[strings.LastIndexByte(v, ',')+1:])
		a, _ = netip.ParseAddr(v)
	}
	if !a.IsValid() {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		a, _ = netip.ParseAddr(host)
	}
	if !a.IsValid() {
		return a
	}
	a = a.WithZone("").Unmap()
	if a.Is6() {
		a = netip.PrefixFrom(a, 64).Masked().Addr()
	}
	return a
}

// netOf names a's network for logs, which never hold a whole address: the /24 of an IPv4
// address, the /48 of an IPv6 one.
func netOf(a netip.Addr) string {
	switch {
	case a.Is4():
		return netip.PrefixFrom(a, 24).Masked().String()
	case a.Is6():
		return netip.PrefixFrom(a, 48).Masked().String()
	}
	return "unknown"
}

// attemptKey is the limiter key of one client address and one server_id.
func attemptKey(a netip.Addr, serverID string) string {
	return a.String() + "|" + serverID[:min(len(serverID), maxKeyServer)]
}
