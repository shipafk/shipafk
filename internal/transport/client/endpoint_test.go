package client_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

// S53 (F-04 AC2, AC3): the client endpoint policy, direct first, relay fallback within
// 5 s on the injected clock, certificate refusal with a typed error for the UI. The
// daemon-level legs run in test/direct (integration tag).

const epServerID = "srv_aaaaaaaaaaaaaaaaaaaaaaaaaa"

const (
	directBase = "wss://direct.example.invalid"
	relayBase  = "wss://relay.example.invalid"
)

type dialMode int32

const (
	dialOK   dialMode = iota // dials its raw loopback server
	dialFail                 // fails at once (connection refused)
	dialHang                 // blackholed: waits until ctx ends
)

// fakeDialer records each Dial (URL and injected-clock time) and acts per mode.
type fakeDialer struct {
	link    conn.Link
	target  string
	clk     clock.Clock
	mode    atomic.Int32
	entered chan struct{}

	mu   sync.Mutex
	urls []string
	at   []time.Time
}

func newFakeDialer(t *testing.T, link conn.Link, clk clock.Clock, mode dialMode) *fakeDialer {
	t.Helper()
	d := &fakeDialer{link: link, clk: clk, entered: make(chan struct{}, 16),
		target: newRawServer(t, func(c *websocket.Conn) { _, _, _ = c.Read(t.Context()) })}
	d.mode.Store(int32(mode))
	return d
}

func (d *fakeDialer) Dial(ctx context.Context, url string) (*conn.Socket, conn.Link, error) {
	d.mu.Lock()
	d.urls = append(d.urls, url)
	d.at = append(d.at, d.clk.Now())
	d.mu.Unlock()
	select {
	case d.entered <- struct{}{}:
	default:
	}
	switch dialMode(d.mode.Load()) {
	case dialFail:
		return nil, 0, errors.New("fake dial refused")
	case dialHang:
		<-ctx.Done()
		return nil, 0, ctx.Err()
	}
	s, err := conn.Dial(ctx, d.target, nil)
	if err != nil {
		return nil, 0, err
	}
	return s, d.link, nil
}

func (d *fakeDialer) calls() ([]string, []time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.urls), slices.Clone(d.at)
}

func requireTimings(t *testing.T) {
	t.Helper()
	if client.DirectAttemptTimeout <= 0 || client.DirectAttemptTimeout >= 5*time.Second {
		t.Fatalf("DirectAttemptTimeout = %v, want above 0 and under the 5 s fallback budget", client.DirectAttemptTimeout)
	}
	if client.DirectCooldown <= 2*time.Millisecond {
		t.Fatalf("DirectCooldown = %v, want a positive cool-down", client.DirectCooldown)
	}
}

func mustEndpoints(t *testing.T, direct string, relays ...string) []client.Endpoint {
	t.Helper()
	eps, err := client.Endpoints(direct, relays, epServerID)
	if err != nil {
		t.Fatalf("Endpoints: %v", err)
	}
	return eps
}

// newPolicy passes direct and relay as given: an untyped nil means the real dial.
func newPolicy(eps []client.Endpoint, clk clock.Clock, direct, relay client.Dialer, roots *x509.CertPool) (*client.EndpointPolicy, <-chan client.EndpointResult) {
	results := make(chan client.EndpointResult, 16)
	return client.NewEndpointPolicy(client.EndpointConfig{
		Endpoints: eps, RootCAs: roots, Clock: clk, Direct: direct, Relay: relay,
		OnResult: func(r client.EndpointResult) { results <- r },
	}), results
}

type dialOut struct {
	sock *conn.Socket
	link conn.Link
	err  error
}

func dialAsync(t *testing.T, p *client.EndpointPolicy) <-chan dialOut {
	ch := make(chan dialOut, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		s, l, err := p.Dial(ctx, "")
		ch <- dialOut{s, l, err}
	}()
	t.Cleanup(func() {
		select {
		case out := <-ch:
			if out.sock != nil {
				_ = out.sock.Close()
			}
		default:
		}
	})
	return ch
}

func keep(t *testing.T, out dialOut) dialOut {
	if out.sock != nil {
		t.Cleanup(func() { _ = out.sock.Close() })
	}
	return out
}

func dialNow(t *testing.T, p *client.EndpointPolicy) dialOut {
	t.Helper()
	return keep(t, recv(t, dialAsync(t, p), "endpoint dial"))
}

// advanceUntil moves fk forward in 100 ms steps up to budget, leaving 20 ms of real time
// after each step, and returns the first value of ch; past budget it only waits (real
// time), so a value arriving later still came within budget on the injected clock.
func advanceUntil[T any](t *testing.T, fk *clock.Fake, budget time.Duration, ch <-chan T) T {
	t.Helper()
	for moved := time.Duration(0); moved < budget; moved += 100 * time.Millisecond {
		select {
		case v := <-ch:
			return v
		case <-time.After(20 * time.Millisecond):
		}
		fk.Advance(100 * time.Millisecond)
	}
	return recv(t, ch, fmt.Sprintf("a result within %v on the injected clock", budget))
}

// F-04 AC2, unit leg: a blackholed direct endpoint is given up and the relay dialled
// within 5 s on the injected clock, with one direct attempt.
func TestF04_A2_directUnreachableFallsBackToRelayWithin5s(t *testing.T) {
	requireTimings(t)
	fk := clock.NewFake(time.Now())
	start := fk.Now()
	direct := newFakeDialer(t, conn.LinkDirect, fk, dialHang)
	relay := newFakeDialer(t, conn.LinkRelay, fk, dialOK)
	eps := mustEndpoints(t, directBase, relayBase)
	p, results := newPolicy(eps, fk, direct, relay, nil)

	got := dialAsync(t, p)
	recv(t, direct.entered, "the direct attempt")
	out := keep(t, advanceUntil(t, fk, 5*time.Second, got))
	if out.err != nil {
		t.Fatalf("Dial: %v, want the relay used", out.err)
	}
	if out.link != conn.LinkRelay {
		t.Errorf("link = %v, want conn.LinkRelay", out.link)
	}
	urls, at := relay.calls()
	if len(urls) != 1 || urls[0] != eps[1].URL {
		t.Fatalf("relay dialled %q, want once %q", urls, eps[1].URL)
	}
	if d := at[0].Sub(start); d > 5*time.Second {
		t.Errorf("relay dialled %v after the connect began on the injected clock, want at most 5 s", d)
	}
	if du, _ := direct.calls(); len(du) != 1 || du[0] != eps[0].URL {
		t.Errorf("direct dialled %q, want once %q", du, eps[0].URL)
	}
	r := recv(t, results, "OnResult")
	if r.Link != conn.LinkRelay || r.DirectErr == nil {
		t.Errorf("OnResult = {%v, %v}, want the relay link and the direct failure", r.Link, r.DirectErr)
	}
}

// F-04 AC2: the direct endpoint is tried first; the relay is not touched when it works.
func TestF04_A2_directUsedFirstWhenReachable(t *testing.T) {
	fk := clock.NewFake(time.Now())
	direct := newFakeDialer(t, conn.LinkDirect, fk, dialOK)
	relay := newFakeDialer(t, conn.LinkRelay, fk, dialOK)
	eps := mustEndpoints(t, directBase, relayBase)
	p, results := newPolicy(eps, fk, direct, relay, nil)

	out := dialNow(t, p)
	if out.err != nil || out.link != conn.LinkDirect {
		t.Fatalf("Dial = (%v, %v), want conn.LinkDirect", out.link, out.err)
	}
	if du, _ := direct.calls(); len(du) != 1 || du[0] != eps[0].URL {
		t.Errorf("direct dialled %q, want once %q", du, eps[0].URL)
	}
	if ru, _ := relay.calls(); len(ru) != 0 {
		t.Errorf("relay dialled %q, want never", ru)
	}
	r := recv(t, results, "OnResult")
	if r.Link != conn.LinkDirect || r.DirectErr != nil {
		t.Errorf("OnResult = {%v, %v}, want {conn.LinkDirect, nil}", r.Link, r.DirectErr)
	}
}

// F-04 AC2, no retry storm: one connect makes at most one direct and one relay attempt.
func TestF04_A2_oneDirectAttemptPerConnectNoRetryStorm(t *testing.T) {
	fk := clock.NewFake(time.Now())
	direct := newFakeDialer(t, conn.LinkDirect, fk, dialFail)
	relay := newFakeDialer(t, conn.LinkRelay, fk, dialFail)
	p, _ := newPolicy(mustEndpoints(t, directBase, relayBase), fk, direct, relay, nil)

	if out := dialNow(t, p); out.err == nil {
		t.Fatalf("Dial succeeded on %v with both endpoints down", out.link)
	}
	du, _ := direct.calls()
	ru, _ := relay.calls()
	if len(du) != 1 || len(ru) != 1 {
		t.Errorf("one connect made %d direct and %d relay attempts, want 1 and 1", len(du), len(ru))
	}
}

// F-04 AC2, flapping direct endpoint: after a fallback the direct endpoint is skipped for
// DirectCooldown on the injected clock, then tried again.
func TestF04_A2_directCooldownAfterFallback(t *testing.T) {
	requireTimings(t)
	fk := clock.NewFake(time.Now())
	direct := newFakeDialer(t, conn.LinkDirect, fk, dialFail)
	relay := newFakeDialer(t, conn.LinkRelay, fk, dialOK)
	p, _ := newPolicy(mustEndpoints(t, directBase, relayBase), fk, direct, relay, nil)

	if out := dialNow(t, p); out.err != nil || out.link != conn.LinkRelay {
		t.Fatalf("first connect = (%v, %v), want the relay", out.link, out.err)
	}
	direct.mode.Store(int32(dialOK)) // the direct endpoint answers again
	if out := dialNow(t, p); out.err != nil || out.link != conn.LinkRelay {
		t.Fatalf("connect right after the fallback = (%v, %v), want the relay", out.link, out.err)
	}
	fk.Advance(client.DirectCooldown - time.Millisecond)
	if out := dialNow(t, p); out.err != nil || out.link != conn.LinkRelay {
		t.Fatalf("connect 1 ms before the cool-down ends = (%v, %v), want the relay", out.link, out.err)
	}
	if du, _ := direct.calls(); len(du) != 1 {
		t.Fatalf("direct dialled %d times within the %v cool-down, want 1", len(du), client.DirectCooldown)
	}
	fk.Advance(2 * time.Millisecond)
	if out := dialNow(t, p); out.err != nil || out.link != conn.LinkDirect {
		t.Fatalf("connect after the cool-down = (%v, %v), want direct", out.link, out.err)
	}
	if du, _ := direct.calls(); len(du) != 2 {
		t.Errorf("direct dialled %d times, want 2", len(du))
	}
}

// PROTOCOL.md 2.5: the list is direct first, then the relays in pairing order, with the
// SPEC 6.1 paths appended.
func TestF04_A2_endpointListDirectFirstThenRelaysWithPaths(t *testing.T) {
	eps, err := client.Endpoints(directBase, []string{"wss://r1.example.invalid", "wss://r2.example.invalid"}, epServerID)
	if err != nil {
		t.Fatalf("Endpoints: %v", err)
	}
	want := []client.Endpoint{
		{Link: conn.LinkDirect, URL: directBase + "/v1/client"},
		{Link: conn.LinkRelay, URL: "wss://r1.example.invalid/v1/client/" + epServerID},
		{Link: conn.LinkRelay, URL: "wss://r2.example.invalid/v1/client/" + epServerID},
	}
	if !reflect.DeepEqual(eps, want) {
		t.Errorf("Endpoints = %+v, want %+v", eps, want)
	}
	eps, err = client.Endpoints("", []string{relayBase}, epServerID)
	if err != nil || !reflect.DeepEqual(eps, []client.Endpoint{{Link: conn.LinkRelay, URL: relayBase + "/v1/client/" + epServerID}}) {
		t.Errorf("relay-only Endpoints = %+v, %v, want the one relay", eps, err)
	}
	eps, err = client.Endpoints(directBase, nil, epServerID)
	if err != nil || !reflect.DeepEqual(eps, want[:1]) {
		t.Errorf("direct-only Endpoints = %+v, %v, want the direct endpoint", eps, err)
	}
}

// No downgrade: a plain ws:// (or non-WebSocket) URL is refused for a non-loopback host;
// ws:// to a loopback address stays allowed for tests (PROTOCOL.md 2.5).
func TestF04_A3_endpointsRefusePlainWsForNonLoopbackHost(t *testing.T) {
	for _, tc := range []struct {
		direct string
		relays []string
	}{
		{"ws://direct.example.invalid", nil},
		{"https://direct.example.invalid", nil},
		{"", []string{"ws://relay.example.invalid"}},
	} {
		if eps, err := client.Endpoints(tc.direct, tc.relays, epServerID); err == nil {
			t.Errorf("Endpoints(%q, %q) = %+v, want an error", tc.direct, tc.relays, eps)
		}
	}
	if eps, err := client.Endpoints("ws://direct.example.invalid", []string{relayBase}, epServerID); err == nil {
		for _, e := range eps {
			if strings.HasPrefix(e.URL, "ws://") {
				t.Errorf("Endpoints kept the plain endpoint %q for a non-loopback host", e.URL)
			}
		}
	}
	if eps, err := client.Endpoints("ws://127.0.0.1:8443", []string{"ws://127.0.0.1:9000"}, epServerID); err != nil || len(eps) != 2 {
		t.Errorf("loopback ws Endpoints = %+v, %v, want both kept", eps, err)
	}
}

// No downgrade: a wss endpoint that fails is never retried as ws. Against a plain HTTP
// server the TLS handshake fails and no HTTP request ever reaches the handler.
func TestF04_A3_wssFailureNeverRetriedAsPlainWs(t *testing.T) {
	var hits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	plain.Config.ErrorLog = log.New(io.Discard, "", 0)
	t.Cleanup(plain.Close)
	fk := clock.NewFake(time.Now())
	relay := newFakeDialer(t, conn.LinkRelay, fk, dialOK)
	eps := mustEndpoints(t, "wss://"+strings.TrimPrefix(plain.URL, "http://"), relayBase)
	p, _ := newPolicy(eps, fk, nil, relay, nil)
	if out := dialNow(t, p); out.err != nil || out.link != conn.LinkRelay {
		t.Fatalf("Dial = (%v, %v), want the relay", out.link, out.err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the plain server got %d HTTP requests, want 0 (a ws:// retry)", n)
	}

	direct := newFakeDialer(t, conn.LinkDirect, fk, dialFail)
	p, _ = newPolicy(mustEndpoints(t, directBase, relayBase), clock.NewFake(time.Now()), direct, relay, nil)
	_ = dialNow(t, p)
	if du, _ := direct.calls(); !reflect.DeepEqual(du, []string{directBase + "/v1/client"}) {
		t.Errorf("direct dialled %q, want only the wss endpoint once", du)
	}
}

// certKit is a CA made at run time; roots trusts only it.
type certKit struct {
	roots *x509.CertPool
	ca    *x509.Certificate
	key   *ecdsa.PrivateKey
}

func ecKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newCertKit(t *testing.T) certKit {
	t.Helper()
	k := ecKey(t)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "endpoint test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	kit := certKit{roots: x509.NewCertPool(), ca: ca, key: k}
	kit.roots.AddCert(ca)
	return kit
}

// leaf signs a server certificate for 127.0.0.1 and localhost, changed by mutate.
func (k certKit) leaf(t *testing.T, mutate func(*x509.Certificate)) (tls.Certificate, []byte) {
	t.Helper()
	lk := ecKey(t)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if mutate != nil {
		mutate(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, k.ca, &lk.PublicKey, k.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: lk}, der
}

// certServer serves wss on loopback with cert. hits counts HTTP requests: 0 means the
// client sent no upgrade, so no Noise or RPC byte.
func certServer(t *testing.T, cert tls.Certificate) (string, *atomic.Int32) {
	t.Helper()
	hits := new(atomic.Int32)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_, _, _ = c.Read(t.Context())
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return "wss://" + strings.TrimPrefix(srv.URL, "https://"), hits
}

// checkNoCertBytes: the error text and the fields of CertError hold no certificate data.
func checkNoCertBytes(t *testing.T, ce *client.CertError, der []byte) {
	t.Helper()
	msg := ce.Error()
	mid := len(der) / 2
	for _, s := range []string{
		"CERTIFICATE",
		base64.StdEncoding.EncodeToString(der)[mid/2 : mid/2+24],
		base64.RawURLEncoding.EncodeToString(der)[mid/2 : mid/2+24],
		hex.EncodeToString(der)[mid : mid+24],
	} {
		if strings.Contains(msg, s) {
			t.Errorf("CertError text carries certificate data (%q)", s)
		}
	}
	ty := reflect.TypeFor[client.CertError]()
	for i := range ty.NumField() {
		switch f := ty.Field(i); f.Type {
		case reflect.TypeFor[[]byte](), reflect.TypeFor[*x509.Certificate](), reflect.TypeFor[[]*x509.Certificate](), reflect.TypeFor[[][]*x509.Certificate]():
			t.Errorf("CertError field %s holds certificate data (%v)", f.Name, f.Type)
		}
	}
}

// refusedForRelay connects with roots trusted, cert on the direct endpoint and a working
// relay; it checks the relay was used, the typed reason, and that the bad endpoint got
// no request.
func refusedForRelay(t *testing.T, roots *x509.CertPool, cert tls.Certificate, der []byte, want client.CertReason) error {
	t.Helper()
	base, hits := certServer(t, cert)
	fk := clock.NewFake(time.Now())
	relay := newFakeDialer(t, conn.LinkRelay, fk, dialOK)
	p, results := newPolicy(mustEndpoints(t, base, relayBase), fk, nil, relay, roots)
	out := dialNow(t, p)
	if out.err != nil || out.link != conn.LinkRelay {
		t.Fatalf("Dial = (%v, %v), want the relay used", out.link, out.err)
	}
	r := recv(t, results, "OnResult")
	if r.Link != conn.LinkRelay {
		t.Errorf("OnResult link = %v, want conn.LinkRelay", r.Link)
	}
	var ce *client.CertError
	if !errors.As(r.DirectErr, &ce) {
		t.Fatalf("OnResult DirectErr = %v (%T), want a *client.CertError for the UI", r.DirectErr, r.DirectErr)
	}
	if ce.Reason != want {
		t.Errorf("CertError.Reason = %v, want %v", ce.Reason, want)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the refused endpoint got %d HTTP requests, want 0 (no upgrade, no Noise or RPC byte)", n)
	}
	checkNoCertBytes(t, ce, der)
	return r.DirectErr
}

// F-04 AC3, unit leg: an expired certificate is refused, the relay is used, the typed
// error says Expired and still unwraps to the x509 cause.
func TestF04_A3_policyExpiredCertRefusedRelayUsed(t *testing.T) {
	kit := newCertKit(t)
	cert, der := kit.leaf(t, func(c *x509.Certificate) {
		c.NotBefore, c.NotAfter = time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour)
	})
	err := refusedForRelay(t, kit.roots, cert, der, client.CertExpired)
	var inv x509.CertificateInvalidError
	if !errors.As(err, &inv) {
		t.Errorf("DirectErr does not unwrap to x509.CertificateInvalidError: %v", err)
	}
}

func TestF04_A3_policyNotYetValidCertRefusedRelayUsed(t *testing.T) {
	kit := newCertKit(t)
	cert, der := kit.leaf(t, func(c *x509.Certificate) {
		c.NotBefore, c.NotAfter = time.Now().Add(24*time.Hour), time.Now().Add(48*time.Hour)
	})
	refusedForRelay(t, kit.roots, cert, der, client.CertNotYetValid)
}

func TestF04_A3_policyWrongHostCertRefusedRelayUsed(t *testing.T) {
	kit := newCertKit(t)
	cert, der := kit.leaf(t, func(c *x509.Certificate) {
		c.Subject.CommonName, c.DNSNames, c.IPAddresses = "other.example.invalid", []string{"other.example.invalid"}, nil
	})
	err := refusedForRelay(t, kit.roots, cert, der, client.CertWrongHost)
	var he x509.HostnameError
	if !errors.As(err, &he) {
		t.Errorf("DirectErr does not unwrap to x509.HostnameError: %v", err)
	}
}

func TestF04_A3_unknownAuthorityCertRefusedRelayUsed(t *testing.T) {
	trusted, other := newCertKit(t), newCertKit(t)
	cert, der := other.leaf(t, nil)
	err := refusedForRelay(t, trusted.roots, cert, der, client.CertUnknownAuthority)
	var ua x509.UnknownAuthorityError
	if !errors.As(err, &ua) {
		t.Errorf("DirectErr does not unwrap to x509.UnknownAuthorityError: %v", err)
	}
}

// Any other certificate verification failure (here a client-auth-only leaf) is Other.
func TestF04_A3_otherCertProblemReasonOther(t *testing.T) {
	kit := newCertKit(t)
	cert, der := kit.leaf(t, func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} })
	refusedForRelay(t, kit.roots, cert, der, client.CertOther)
}

// The injected root pool is honoured: a leaf of the trusted test CA connects directly.
func TestF04_A3_trustedRootPoolDirectUsed(t *testing.T) {
	kit := newCertKit(t)
	cert, _ := kit.leaf(t, nil)
	base, hits := certServer(t, cert)
	fk := clock.NewFake(time.Now())
	relay := newFakeDialer(t, conn.LinkRelay, fk, dialOK)
	p, results := newPolicy(mustEndpoints(t, base, relayBase), fk, nil, relay, kit.roots)
	if out := dialNow(t, p); out.err != nil || out.link != conn.LinkDirect {
		t.Fatalf("Dial = (%v, %v), want direct with the trusted test CA", out.link, out.err)
	}
	if r := recv(t, results, "OnResult"); r.Link != conn.LinkDirect || r.DirectErr != nil {
		t.Errorf("OnResult = {%v, %v}, want {conn.LinkDirect, nil}", r.Link, r.DirectErr)
	}
	if ru, _ := relay.calls(); len(ru) != 0 || hits.Load() != 1 {
		t.Errorf("relay dialled %d times and direct served %d requests, want 0 and 1", len(ru), hits.Load())
	}
}

// F-04 AC3: when the relay fails too, the certificate problem still reaches the caller
// through the Dial error.
func TestF04_A3_certErrorReturnedWhenRelayAlsoFails(t *testing.T) {
	kit := newCertKit(t)
	cert, _ := kit.leaf(t, func(c *x509.Certificate) {
		c.NotBefore, c.NotAfter = time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour)
	})
	base, _ := certServer(t, cert)
	fk := clock.NewFake(time.Now())
	relay := newFakeDialer(t, conn.LinkRelay, fk, dialFail)
	p, _ := newPolicy(mustEndpoints(t, base, relayBase), fk, nil, relay, kit.roots)
	out := dialNow(t, p)
	if out.err == nil {
		t.Fatalf("Dial succeeded on %v, want an error", out.link)
	}
	var ce *client.CertError
	if !errors.As(out.err, &ce) || ce.Reason != client.CertExpired {
		t.Errorf("Dial error = %v, want it to carry a *client.CertError with reason Expired", out.err)
	}
}
