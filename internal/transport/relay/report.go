package relay

// Reporting to the control plane: a Usage that sends the relayed bytes to
// POST /v1/relay/usage and takes from the answer each server's total over all relays and its
// monthly allowance. The relay keeps no database: bytes not yet reported are lost when it
// stops, and the totals come back with the first answer after a start.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
)

const (
	envRelayToken = "RELAY_TOKEN" // the bearer token of the reports

	reportEvery   = time.Minute      // unreported bytes are sent this often
	reportCheck   = time.Second      // and a server that just connected within this
	reportTimeout = 10 * time.Second // one request
	reportServers = 500              // servers in one batch at most
	reportAnswer  = 1 << 20          // bytes of an answer that are read
	reportPath    = "/v1/relay/usage"
)

// Fixed texts: they quote neither the token nor the URL, which could hold one.
var (
	errReportPair = errors.New("-control-url and the " + envRelayToken + " environment variable must be set together")
	errControlURL = errors.New("-control-url must be an https URL without user, query or fragment")
)

// ReporterConfig configures a Reporter. A nil Clock means clock.Real; a nil Logger means
// slog.Default(); a nil Client means one with the standard certificate checks.
type ReporterConfig struct {
	ControlURL string // https
	Token      string
	Clock      clock.Clock
	Logger     *slog.Logger
	Client     *http.Client
}

// Reporter is a Usage that reports to the control plane while Run runs. A batch belongs to
// one month (UTC) and keeps its id until it is answered, so it counts once.
type Reporter struct {
	endpoint string
	token    string
	clk      clock.Clock
	log      *slog.Logger
	client   *http.Client
	ids      *id.Generator

	mu       sync.Mutex
	month    int              // the month of used, pending and inflight
	used     map[string]int64 // as last answered, plus answered batches
	inflight map[string]int64 // in the batch that waits for its answer
	pending  map[string]int64 // in no batch yet
	allowed  map[string]int64 // the allowance as last answered
	ask      map[string]bool  // connected and not asked about yet
	fresh    bool             // a server connected since the last round
	flight   *usageBatch      // sent, not answered
	old      []*usageBatch    // what was left of the month before
	changed  func(serverID string)
}

// usageBatch is the body of one report.
type usageBatch struct {
	ID      string        `json:"batch"`
	Month   string        `json:"month"`
	Servers []serverBytes `json:"servers"`
	month   int
}

type serverBytes struct {
	ServerID string `json:"server_id"`
	Bytes    int64  `json:"bytes"`
}

type serverAnswer struct {
	ServerID  string `json:"server_id"`
	Used      *int64 `json:"used"`
	Allowance *int64 `json:"allowance"`
}

// NewReporter validates cfg. It opens no connection.
func NewReporter(cfg ReporterConfig) (*Reporter, error) {
	u, err := url.Parse(cfg.ControlURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errControlURL
	}
	if cfg.Token == "" {
		return nil, errReportPair
	}
	r := &Reporter{
		endpoint: strings.TrimRight(cfg.ControlURL, "/") + reportPath,
		token:    cfg.Token,
		clk:      cfg.Clock,
		log:      cfg.Logger,
		used:     map[string]int64{},
		inflight: map[string]int64{},
		pending:  map[string]int64{},
		allowed:  map[string]int64{},
		ask:      map[string]bool{},
	}
	if r.clk == nil {
		r.clk = clock.Real{}
	}
	if r.log == nil {
		r.log = slog.Default()
	}
	r.ids = id.NewGenerator(r.clk.Now)
	var hc http.Client
	if cfg.Client != nil {
		hc = *cfg.Client
	} else {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		hc.Transport = t
	}
	// The token goes to the configured address only.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r.client = &hc
	return r, nil
}

// reportingFor is the Reporter of the relay program's settings: nil without both, an error
// with only one.
func reportingFor(controlURL, token string, clk clock.Clock, log *slog.Logger) (*Reporter, error) {
	switch {
	case controlURL == "" && token == "":
		return nil, nil
	case controlURL == "" || token == "":
		return nil, errReportPair
	}
	return NewReporter(ReporterConfig{ControlURL: controlURL, Token: token, Clock: clk, Logger: log})
}

// Add implements Usage.
func (r *Reporter) Add(serverID string, at time.Time, n int64) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.roll(monthOf(at))
	r.pending[serverID] += n
	return r.total(serverID)
}

// Total implements Usage.
func (r *Reporter) Total(serverID string, at time.Time) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := monthOf(at)
	r.roll(m)
	if m != r.month {
		return 0
	}
	return r.total(serverID)
}

// Allowance is the allowance of serverID as the control plane last answered it; it is the
// source for Limits.Allowance.
func (r *Reporter) Allowance(serverID string) (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.allowed[serverID]
	return a, ok
}

// total is the count of the current month. The caller holds mu.
func (r *Reporter) total(serverID string) int64 {
	return r.used[serverID] + r.inflight[serverID] + r.pending[serverID]
}

// roll starts month m: the counts start at zero, and what was not reported stays in
// batches of its own month. The caller holds mu.
func (r *Reporter) roll(m int) {
	if m <= r.month {
		return
	}
	var left *usageBatch
	for sid, n := range r.pending {
		if left == nil || len(left.Servers) == reportServers {
			left = r.newBatch(r.month)
			r.old = append(r.old, left)
		}
		left.Servers = append(left.Servers, serverBytes{sid, n})
	}
	// Only the month just ended is still sent, so an outage does not pile up batches.
	for len(r.old) > 0 && r.old[0].month < m-1 {
		r.old = r.old[1:]
	}
	if r.flight != nil && r.flight.month < m-1 {
		r.flight = nil
	}
	clear(r.used)
	clear(r.inflight)
	clear(r.pending)
	r.month = m
}

func (r *Reporter) newBatch(month int) *usageBatch {
	return &usageBatch{ID: r.ids.ULID(), month: month, Month: fmt.Sprintf("%04d-%02d", (month-1)/12, (month-1)%12+1)}
}

// next is the batch to send now, nil when there is nothing. The caller holds mu.
func (r *Reporter) next() *usageBatch {
	switch {
	case r.flight != nil:
		return r.flight
	case len(r.old) > 0:
		r.flight, r.old = r.old[0], r.old[1:]
		return r.flight
	case len(r.pending)+len(r.ask) == 0:
		return nil
	}
	b := r.newBatch(r.month)
	add := func(sid string) {
		if len(b.Servers) == reportServers {
			return
		}
		n := r.pending[sid]
		b.Servers = append(b.Servers, serverBytes{sid, n})
		r.inflight[sid] += n
		delete(r.pending, sid)
		delete(r.ask, sid)
	}
	for sid := range r.ask { // first those that just connected
		add(sid)
	}
	for sid := range r.pending {
		add(sid)
	}
	r.flight = b
	return b
}

// batches is how many batches one round sends at most, so that traffic that goes on during
// a round waits for the next one. The caller holds mu.
func (r *Reporter) batches() int {
	servers := len(r.pending)
	for sid := range r.ask {
		if _, ok := r.pending[sid]; !ok {
			servers++
		}
	}
	n := len(r.old) + (servers+reportServers-1)/reportServers
	if r.flight != nil {
		n++
	}
	return n
}

func (r *Reporter) connected(serverID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ask[serverID], r.fresh = true, true
}

func (r *Reporter) onAnswer(fn func(serverID string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changed = fn
}

// Run reports until ctx ends: every reportEvery, and within reportCheck after a server
// connected.
func (r *Reporter) Run(ctx context.Context) {
	tick := r.clk.NewTicker(reportCheck)
	defer tick.Stop()
	last := r.clk.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C():
		}
		now := r.clk.Now()
		r.mu.Lock()
		due := r.fresh || now.Sub(last) >= reportEvery
		r.mu.Unlock()
		if due {
			last = now
			r.round(ctx)
		}
	}
}

// round sends what is due. It stops at the first batch without an answer, which is sent
// again with the same id in a later round.
func (r *Reporter) round(ctx context.Context) {
	r.mu.Lock()
	r.roll(monthOf(r.clk.Now()))
	n := r.batches()
	r.fresh = false
	r.mu.Unlock()
	for range n {
		r.mu.Lock()
		b := r.next()
		r.mu.Unlock()
		if b == nil {
			return
		}
		answer, err := r.send(ctx, b)
		if err != nil {
			if ctx.Err() == nil {
				r.log.Warn("relay: usage not reported", "reason", err.Error())
			}
			return
		}
		r.apply(b, answer)
	}
}

// send posts one batch. Its errors are safe to log.
func (r *Reporter) send(ctx context.Context, b *usageBatch) ([]serverAnswer, error) {
	body, err := json.Marshal(b)
	if err != nil {
		return nil, errors.New("the batch could not be encoded")
	}
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("the request could not be made")
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := r.client.Do(req)
	if err != nil { // the library's text can quote what was sent
		return nil, errors.New("the control plane did not answer")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the control plane answered status %d", res.StatusCode)
	}
	var out struct {
		Servers []serverAnswer `json:"servers"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, reportAnswer)).Decode(&out) != nil {
		return nil, errors.New("the answer of the control plane was not understood")
	}
	return out.Servers, nil
}

// apply takes the answer to b.
func (r *Reporter) apply(b *usageBatch, answer []serverAnswer) {
	r.mu.Lock()
	if r.flight != b {
		r.mu.Unlock()
		return
	}
	r.flight = nil
	current := b.month == r.month
	sent := map[string]bool{}
	for _, s := range b.Servers {
		sent[s.ServerID] = true
		if current {
			r.used[s.ServerID] += s.Bytes
			delete(r.inflight, s.ServerID)
		}
	}
	var changed []string
	for _, s := range answer {
		if !sent[s.ServerID] || s.Used == nil || s.Allowance == nil || *s.Used < 0 || *s.Allowance < 0 {
			continue
		}
		if current {
			r.used[s.ServerID] = *s.Used
		}
		r.allowed[s.ServerID] = *s.Allowance
		changed = append(changed, s.ServerID)
	}
	fn := r.changed
	r.mu.Unlock()
	if fn != nil {
		for _, sid := range changed {
			fn(sid)
		}
	}
}
