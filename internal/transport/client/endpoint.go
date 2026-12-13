package client

// The endpoint policy (F-04, PROTOCOL.md 2.5): the pairing string's direct URL first, then
// its relays. An EndpointPolicy is the Config.Dialer of a Client; the url argument of Dial
// is ignored, the list decides. A refused direct certificate never fails silently: the
// relay is used and OnResult reports the *CertError in DirectErr, so the app can show the
// certificate problem (S-41); when no endpoint connects, the Dial error carries it.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

// DirectAttemptTimeout bounds the one direct attempt of a connect on the policy clock: a
// blackholed direct endpoint is given up after 3 s, leaving 2 s of the 5 s fallback
// budget of F-04 AC2 for the relay dial. DirectCooldown: after a fallback to the relay,
// the direct endpoint is tried only after the relays for 60 s, so a flapping direct
// endpoint costs at most one failed direct attempt a minute instead of one per redial.
//
// RelayAttemptTimeout bounds each relay attempt on the policy clock, so a blackholed relay
// instance costs one attempt and the next relay is tried inside the 10 s failover budget
// of F-03 AC3 (direct 3 s, then 4 s per relay). RelayFailMemory: a relay that failed goes
// after the others for this long (in memory only), so the next connects start with a live
// instance; it is never dropped from the list (RELAY-MULTI).
const (
	DirectAttemptTimeout = 3 * time.Second
	DirectCooldown       = 60 * time.Second
	RelayAttemptTimeout  = 4 * time.Second
	RelayFailMemory      = 60 * time.Second
)

var (
	errNoEndpoints = errors.New("client: no endpoint to dial")
	// ErrDirectTimeout is the DirectErr of a direct endpoint that did not connect within
	// DirectAttemptTimeout.
	ErrDirectTimeout = errors.New("client: direct endpoint did not answer in time")
	errEndpointURL   = errors.New("client: endpoint URL must be wss:// without a trailing slash, or ws:// to a loopback address")
	errServerID      = errors.New("client: a relay endpoint needs the server id")
)

// Endpoint is one entry of the ordered endpoint list.
type Endpoint struct {
	Link conn.Link // conn.LinkDirect or conn.LinkRelay
	URL  string    // full URL including the SPEC 6.1 path
}

// Endpoints builds the endpoint list from the pairing string's direct URL (may be empty)
// and relay URLs for serverID: direct first, then the relays in pairing order, each with
// its SPEC 6.1 path. Plain ws:// is refused for a non-loopback host.
func Endpoints(direct string, relays []string, serverID string) ([]Endpoint, error) {
	var eps []Endpoint
	if direct != "" {
		if err := checkBase(direct); err != nil {
			return nil, err
		}
		eps = append(eps, Endpoint{Link: conn.LinkDirect, URL: direct + "/v1/client"})
	}
	for _, r := range relays {
		if err := checkBase(r); err != nil {
			return nil, err
		}
		if serverID == "" {
			return nil, errServerID
		}
		eps = append(eps, Endpoint{Link: conn.LinkRelay, URL: r + "/v1/client/" + url.PathEscape(serverID)})
	}
	if len(eps) == 0 {
		return nil, errNoEndpoints
	}
	return eps, nil
}

func checkBase(raw string) error {
	if strings.HasSuffix(raw, "/") || relayclient.CheckURL(raw) != nil {
		return errEndpointURL
	}
	return nil
}

// CertReason classifies a refused direct certificate for the UI.
type CertReason int

// The certificate reasons.
const (
	CertExpired CertReason = iota + 1
	CertNotYetValid
	CertWrongHost
	CertUnknownAuthority
	CertOther
)

func (r CertReason) String() string {
	switch r {
	case CertExpired:
		return "expired"
	case CertNotYetValid:
		return "not yet valid"
	case CertWrongHost:
		return "wrong host"
	case CertUnknownAuthority:
		return "unknown authority"
	}
	return "other"
}

// CertError is a refused direct certificate. Its text is fixed per reason and it holds no
// certificate bytes or chain of its own; it wraps the x509 cause for errors.Is and As.
type CertError struct {
	Reason CertReason
	cause  error
}

func (e *CertError) Error() string {
	return "client: direct endpoint certificate refused: " + e.Reason.String()
}

func (e *CertError) Unwrap() error { return e.cause }

// certError returns err as a *CertError when it is a certificate verification failure,
// otherwise err itself. The cause kept is the x509 error, not the TLS error that carries
// the presented chain.
func certError(err error) error {
	var (
		he  x509.HostnameError
		ua  x509.UnknownAuthorityError
		inv x509.CertificateInvalidError
		cve *tls.CertificateVerificationError
	)
	switch {
	case errors.As(err, &he):
		return &CertError{Reason: CertWrongHost, cause: he}
	case errors.As(err, &ua):
		return &CertError{Reason: CertUnknownAuthority, cause: ua}
	case errors.As(err, &inv):
		reason := CertOther
		if inv.Reason == x509.Expired {
			// x509 reports both ends of the validity window as Expired; TLS verified
			// against the system time.
			reason = CertExpired
			if inv.Cert != nil && time.Now().Before(inv.Cert.NotBefore) {
				reason = CertNotYetValid
			}
		}
		return &CertError{Reason: reason, cause: inv}
	case errors.As(err, &cve):
		return &CertError{Reason: CertOther, cause: cve.Err}
	}
	return err
}

// EndpointResult is what one Dial used.
type EndpointResult struct {
	Link      conn.Link // the endpoint the connection uses
	DirectErr error     // why the direct endpoint was not used; nil when it was
}

// EndpointConfig configures an EndpointPolicy.
type EndpointConfig struct {
	Endpoints []Endpoint
	RootCAs   *x509.CertPool       // nil: the system roots
	Clock     clock.Clock          // nil: clock.Real
	Direct    Dialer               // nil: verified TLS WebSocket dial with RootCAs
	Relay     Dialer               // nil: RelayDialer
	OnResult  func(EndpointResult) // may be nil; called after every Dial that returned a socket
}

// EndpointPolicy dials direct first and falls back to the relays in pairing order. One
// connect makes at most one attempt per endpoint; during DirectCooldown the direct endpoint
// goes last, and a relay that failed within RelayFailMemory goes after the other relays.
type EndpointPolicy struct {
	cfg EndpointConfig

	mu          sync.Mutex
	directErr   error                // the last direct failure that led to a fallback
	failedAt    time.Time            // when, on cfg.Clock
	relayFailed map[string]time.Time // relay endpoint URL -> its last failure, on cfg.Clock
}

// NewEndpointPolicy returns the policy for cfg.
func NewEndpointPolicy(cfg EndpointConfig) *EndpointPolicy {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Direct == nil {
		cfg.Direct = verifiedDialer(cfg.RootCAs)
	}
	if cfg.Relay == nil {
		cfg.Relay = RelayDialer{}
	}
	return &EndpointPolicy{cfg: cfg, relayFailed: map[string]time.Time{}}
}

// Dial implements Dialer. The url argument is ignored.
func (p *EndpointPolicy) Dial(ctx context.Context, _ string) (*conn.Socket, conn.Link, error) {
	p.mu.Lock()
	now := p.cfg.Clock.Now()
	directErr := p.directErr
	cooling := directErr != nil && now.Sub(p.failedAt) < DirectCooldown
	var direct, relays, failed []Endpoint
	for _, ep := range p.cfg.Endpoints {
		at, ok := p.relayFailed[ep.URL]
		switch {
		case ep.Link == conn.LinkDirect:
			direct = append(direct, ep)
		case ok && now.Sub(at) < RelayFailMemory:
			failed = append(failed, ep)
		default:
			relays = append(relays, ep)
		}
	}
	p.mu.Unlock()

	relays = append(relays, failed...)
	order := slices.Concat(direct, relays)
	if cooling {
		order = slices.Concat(relays, direct)
	}
	if len(order) == 0 {
		return nil, 0, errNoEndpoints
	}

	var errs []error
	for _, ep := range order {
		if ep.Link == conn.LinkDirect {
			sock, err := p.dialDirect(ctx, ep.URL)
			if err == nil {
				p.mu.Lock()
				p.directErr = nil
				p.mu.Unlock()
				p.report(EndpointResult{Link: conn.LinkDirect})
				return sock, conn.LinkDirect, nil
			}
			directErr, cooling = err, false
			errs = append(errs, err)
			continue
		}
		sock, err := p.dialRelay(ctx, ep.URL)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !cooling && directErr != nil && len(direct) > 0 {
			p.mu.Lock()
			p.directErr, p.failedAt = directErr, p.cfg.Clock.Now()
			p.mu.Unlock()
		}
		p.report(EndpointResult{Link: conn.LinkRelay, DirectErr: directErr})
		return sock, conn.LinkRelay, nil
	}
	return nil, 0, errors.Join(errs...)
}

// dialRelay makes the one attempt at relay endpoint u of a connect, bounded by
// RelayAttemptTimeout on the policy clock, and remembers its outcome for the order of the
// next connects. A connect the caller abandoned is not held against the relay.
func (p *EndpointPolicy) dialRelay(ctx context.Context, u string) (*conn.Socket, error) {
	actx, cancel := context.WithCancel(ctx)
	t := p.cfg.Clock.AfterFunc(RelayAttemptTimeout, cancel)
	sock, _, err := p.cfg.Relay.Dial(actx, u)
	t.Stop()
	cancel()
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case err == nil:
		delete(p.relayFailed, u)
	case ctx.Err() == nil:
		p.relayFailed[u] = p.cfg.Clock.Now()
	}
	return sock, err
}

// dialDirect makes the one direct attempt of a connect, bounded by DirectAttemptTimeout on
// the policy clock; a certificate failure comes back as a *CertError.
func (p *EndpointPolicy) dialDirect(ctx context.Context, u string) (*conn.Socket, error) {
	actx, cancel := context.WithCancelCause(ctx)
	t := p.cfg.Clock.AfterFunc(DirectAttemptTimeout, func() { cancel(ErrDirectTimeout) })
	sock, _, err := p.cfg.Direct.Dial(actx, u)
	t.Stop()
	timedOut := errors.Is(context.Cause(actx), ErrDirectTimeout)
	cancel(nil)
	switch {
	case err != nil && timedOut:
		return nil, ErrDirectTimeout
	case err != nil:
		return nil, certError(err)
	}
	return sock, nil
}

func (p *EndpointPolicy) report(r EndpointResult) {
	if p.cfg.OnResult != nil {
		p.cfg.OnResult(r)
	}
}

// tlsDialer dials a direct endpoint with the standard certificate checks against roots
// (nil: the system roots) and TLS 1.2 at least. It never skips verification and never
// rewrites wss to ws.
type tlsDialer struct{ http *http.Client }

func verifiedDialer(roots *x509.CertPool) tlsDialer {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	return tlsDialer{http: &http.Client{Transport: t}}
}

func (d tlsDialer) Dial(ctx context.Context, u string) (*conn.Socket, conn.Link, error) {
	if relayclient.CheckURL(u) != nil {
		return nil, 0, errEndpointURL
	}
	ws, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: d.http})
	if err != nil {
		return nil, 0, err
	}
	return conn.NewSocket(ws), conn.LinkDirect, nil
}
