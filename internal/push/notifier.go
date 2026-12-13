package push

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
)

// Retry queue (PUSH-RETRY). A push is tried at once, then again after a backoff that doubles
// from RetryMin to RetryMax, each wait drawn from its upper quarter (jitter) and never below
// RetryMin. It is dropped with a warning when the next try would fall after RetryCutoff or
// after its ttl, both counted from Notify. 429 waits at least Retry-After; 403 drops it and
// clears the device's push_reg_id; any other 4xx drops it; 5xx and transport errors retry.
// The queue lives in memory only and holds at most QueueSize pushes, waiting or in flight;
// beyond that a push is dropped with a warning. Nothing waits for the gateway.
const (
	RetryMin         = time.Second
	RetryMax         = 60 * time.Second
	RetryCutoff      = 10 * time.Minute
	DefaultQueueSize = 256

	maxCollapse    = 64               // ASCII characters (PROTOCOL.md 11.3)
	withdrawTTL    = time.Hour        // ttl of a withdraw: as long as the alerts it removes may wait
	requestTimeout = 30 * time.Second // one HTTP attempt
	maxResponse    = 4 << 10          // response bytes read before the connection is reused
)

var (
	errClosed      = errors.New("push: the notifier is closed")
	errCategory    = errors.New("push: unknown notification category")
	errCollapse    = errors.New("push: the collapse key is not at most 64 ASCII characters")
	errTTL         = errors.New("push: ttl is under one second")
	errRegID       = errors.New("push: not a push registration id")
	errGatewayURL  = errors.New("push: the gateway URL is not an https URL with a host")
	errMissingDeps = errors.New("push: the notifier needs a database and the server identity")
)

// Content is one notification. Title, Body and IDs travel only inside sealed; Collapse
// and TTL travel in clear.
type Content struct {
	Title    string
	Body     string
	IDs      map[string]string
	Collapse string
	TTL      time.Duration
}

// NotifierConfig is what NewNotifier needs.
type NotifierConfig struct {
	DB         *sql.DB
	Server     *identity.Server
	Clock      clock.Clock
	Logger     *slog.Logger
	GatewayURL string         // empty means the brand-derived default
	RootCAs    *x509.CertPool // nil means the system roots
	Jitter     *rand.Rand     // nil means a random source
	QueueSize  int            // 0 means DefaultQueueSize
}

// Notifier sends pushes through the gateway and deletes registrations. It never logs push
// content or a push_reg_id, and its errors carry neither.
type Notifier struct {
	db     *sql.DB
	srv    *identity.Server
	clk    clock.Clock
	log    *slog.Logger
	base   string
	client *http.Client
	tr     *http.Transport
	limit  int
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	jitter  *rand.Rand
	pending int
	timers  map[*job]clock.Timer
	closed  bool
}

// job is one queued POST /v1/push; ts and sig are made afresh for every attempt.
type job struct {
	device   string
	req      PushRequest
	deadline time.Time
	tries    int
}

// NewNotifier returns a Notifier. The gateway URL must be https; TLS is 1.2 or later with
// the standard certificate checks.
func NewNotifier(cfg NotifierConfig) (*Notifier, error) {
	if cfg.DB == nil || cfg.Server == nil {
		return nil, errMissingDeps
	}
	raw := cfg.GatewayURL
	if raw == "" {
		raw = brand.PushGatewayURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errGatewayURL
	}
	n := &Notifier{
		db: cfg.DB, srv: cfg.Server, clk: cfg.Clock, log: cfg.Logger, jitter: cfg.Jitter,
		base: strings.TrimSuffix(u.String(), "/"), limit: cfg.QueueSize, timers: map[*job]clock.Timer{},
	}
	if n.clk == nil {
		n.clk = clock.Real{}
	}
	if n.log == nil {
		n.log = slog.New(slog.DiscardHandler)
	}
	if n.jitter == nil {
		n.jitter = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	}
	if n.limit <= 0 {
		n.limit = DefaultQueueSize
	}
	n.tr = http.DefaultTransport.(*http.Transport).Clone()
	n.tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: cfg.RootCAs}
	n.client = &http.Client{
		Transport: n.tr,
		Timeout:   requestTimeout,
		// A redirect would carry the signed body elsewhere: take the 3xx as the answer.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	n.ctx, n.cancel = context.WithCancel(context.Background())
	return n, nil
}

// Notify queues one alert per eligible device and returns without waiting for the gateway.
// A device is skipped when it is unknown or revoked, has no push_reg_id, has category
// toggled off or is in quiet hours (Suppressed, on the injected clock).
func (n *Notifier) Notify(ctx context.Context, deviceIDs []string, category string, c Content) error {
	if !Defaults().Categories.on(category) {
		return errCategory
	}
	if !validCollapse(c.Collapse) {
		return errCollapse
	}
	if c.TTL < time.Second {
		return errTTL
	}
	pt, err := plaintext(c)
	if err != nil {
		return err
	}
	now := n.clk.Now()
	for _, id := range deviceIDs {
		d, ok := n.device(ctx, id)
		if !ok {
			continue
		}
		s, err := Parse(d.notify)
		if err != nil {
			n.log.Warn("push skipped: unreadable notification settings", "device", id)
			continue
		}
		if Suppressed(s, category, now) {
			continue
		}
		sealed, err := Seal(n.srv.ID(), d.noise, pt)
		if err != nil {
			n.log.Warn("push skipped: not sealed", "device", id, "error_type", fmt.Sprintf("%T", err))
			continue
		}
		n.enqueue(&job{device: id, deadline: now.Add(min(RetryCutoff, c.TTL)), req: PushRequest{
			PushRegID: d.reg, Kind: kindAlert, Category: category, Collapse: c.Collapse,
			TTL: uint64(c.TTL / time.Second), Sealed: sealed,
		}})
	}
	return nil
}

// Withdraw queues a withdraw of the approval notification with collapse key collapse (the
// approval id) to the device's registration (PROTOCOL.md 11.3). Toggles and quiet hours do
// not apply: it only removes what is shown.
func (n *Notifier) Withdraw(ctx context.Context, deviceID, collapse string) error {
	if collapse == "" || !validCollapse(collapse) {
		return errCollapse
	}
	d, ok := n.device(ctx, deviceID)
	if !ok {
		return nil
	}
	n.enqueue(&job{device: deviceID, deadline: n.clk.Now().Add(min(RetryCutoff, withdrawTTL)), req: PushRequest{
		PushRegID: d.reg, Kind: kindWithdraw, Category: "approval", Collapse: collapse,
		TTL: uint64(withdrawTTL / time.Second),
	}})
	return nil
}

// Delete deletes a registration at the gateway, signed by the server (member.PushRegistrar).
// It returns at once; the one attempt runs in the background and a failure is logged by
// error type only, so it never holds up a revoke.
func (n *Notifier) Delete(_ context.Context, pushRegID string) error {
	if !validRegID(pushRegID) {
		return errRegID
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return errClosed
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		body, err := DeleteBody(n.srv, pushRegID, uint64(n.clk.Now().UnixMilli()))
		status := 0
		if err == nil {
			status, _, err = n.do(http.MethodDelete, regPath+pushRegID, body)
		}
		switch {
		case err != nil:
			n.log.Warn("push registration not deleted", "error_type", fmt.Sprintf("%T", err))
		case status/100 != 2:
			n.log.Warn("push registration not deleted", "status", status)
		}
	}()
	return nil
}

// Close stops the retry queue, drops what is pending and waits for requests in flight,
// which it cancels.
func (n *Notifier) Close() error {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil
	}
	n.closed = true
	for _, t := range n.timers {
		t.Stop()
	}
	clear(n.timers)
	n.mu.Unlock()
	n.cancel()
	n.wg.Wait()
	n.tr.CloseIdleConnections()
	return nil
}

type target struct {
	noise  []byte
	reg    string
	notify string
}

// device reads an active device of an active member that has a push registration.
func (n *Notifier) device(ctx context.Context, id string) (target, bool) {
	var d target
	var reg sql.NullString
	err := n.db.QueryRowContext(ctx, `SELECT d.noise_pubkey, d.push_reg_id, d.notify FROM devices d
		JOIN members m ON m.id = d.member_id
		WHERE d.id = ? AND d.revoked_at IS NULL AND m.removed_at IS NULL`, id).Scan(&d.noise, &reg, &d.notify)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return d, false
	case err != nil:
		n.log.Warn("push skipped: device not read", "device", id, "error_type", fmt.Sprintf("%T", err))
		return d, false
	}
	d.reg = reg.String
	return d, reg.Valid && reg.String != ""
}

func (n *Notifier) enqueue(j *job) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	if n.pending >= n.limit {
		n.log.Warn("push dropped: queue full", "device", j.device, "queue_size", n.limit)
		return
	}
	n.pending++
	n.wg.Add(1)
	go n.run(j)
}

// run makes one attempt and decides what happens next.
func (n *Notifier) run(j *job) {
	defer n.wg.Done()
	start := n.clk.Now()
	r := j.req
	r.TS = uint64(start.UnixMilli())
	body, err := PushBody(n.srv, r)
	if err != nil {
		n.log.Warn("push dropped: request not built", "device", j.device, "error_type", fmt.Sprintf("%T", err))
		n.finish()
		return
	}
	status, after, err := n.do(http.MethodPost, pushPath, body)
	switch {
	case err != nil || status >= 500:
		n.retry(j, start, 0)
	case status/100 == 2:
		n.finish()
	case status == http.StatusTooManyRequests:
		n.retry(j, start, after)
	case status == http.StatusForbidden:
		n.clearRegistration(j)
		n.finish()
	default:
		n.log.Warn("push dropped: gateway refused it", "device", j.device, "status", status)
		n.finish()
	}
}

// retry schedules the next attempt a backoff after the start of the one that failed, so a
// slow answer does not stretch the schedule, and at least Retry-After after the answer; it
// drops the push when that would be after its deadline.
func (n *Notifier) retry(j *job, start time.Time, after time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	now := n.clk.Now()
	next := start.Add(n.backoffLocked(j.tries))
	if wait := now.Add(after); wait.After(next) {
		next = wait
	}
	j.tries++
	if next.After(j.deadline) {
		n.pending--
		n.log.Warn("push dropped: retry window or ttl over", "device", j.device, "attempts", j.tries)
		return
	}
	n.timers[j] = n.clk.AfterFunc(next.Sub(now), func() { n.fire(j) })
}

func (n *Notifier) fire(j *job) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.timers, j)
	if n.closed {
		return
	}
	n.wg.Add(1)
	go n.run(j)
}

func (n *Notifier) finish() {
	n.mu.Lock()
	n.pending--
	n.mu.Unlock()
}

// backoffLocked is the wait after try number tries (0 for the first): RetryMin doubled per
// try up to RetryMax, minus up to a quarter of it, never below RetryMin.
func (n *Notifier) backoffLocked(tries int) time.Duration {
	base := RetryMax
	if tries < 6 {
		base = min(RetryMin<<tries, RetryMax)
	}
	return max(base-time.Duration(n.jitter.Int64N(int64(base/4)+1)), RetryMin)
}

// clearRegistration forgets the push_reg_id the gateway no longer knows (403), unless the
// device registered another one meanwhile.
func (n *Notifier) clearRegistration(j *job) {
	_, err := n.db.ExecContext(n.ctx, `UPDATE devices SET push_reg_id = NULL WHERE id = ? AND push_reg_id = ?`, j.device, j.req.PushRegID)
	if err != nil {
		n.log.Warn("push registration not cleared", "device", j.device, "error_type", fmt.Sprintf("%T", err))
		return
	}
	n.log.Info("push registration cleared: unknown to the gateway", "device", j.device)
}

// do sends one request and returns the status and a Retry-After in whole seconds.
func (n *Notifier) do(method, path string, body []byte) (int, time.Duration, error) {
	req, err := http.NewRequestWithContext(n.ctx, method, n.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
	var after time.Duration
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		after = time.Duration(min(s, int(RetryCutoff/time.Second))) * time.Second
	}
	return resp.StatusCode, after, nil
}

// validCollapse reports whether s is at most 64 ASCII characters.
func validCollapse(s string) bool {
	if len(s) > maxCollapse {
		return false
	}
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
