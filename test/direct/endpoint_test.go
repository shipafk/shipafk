//go:build integration

package direct_test

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/direct"
	"github.com/shipafk/shipafk/internal/transport/relay"
	"github.com/shipafk/shipafk/test/harness"
)

// S53 (F-04 AC2, AC3) end to end: the real daemon with its direct listener and a real
// loopback relay; the Go client connects through client.EndpointPolicy on a fake clock.

// newCAWith is newCA with the leaf template changed by mutate before signing.
func newCAWith(t *testing.T, mutate func(leaf *x509.Certificate)) testCA {
	t.Helper()
	caKey, leafKey := genKey(t), genKey(t)
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "endpoint test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	mutate(leafTmpl)
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ca := testCA{
		pool:     x509.NewCertPool(),
		certFile: filepath.Join(dir, "cert.pem"),
		keyFile:  filepath.Join(dir, "key.pem"),
		keyPEM:   string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})),
	}
	ca.pool.AddCert(caCert)
	if err := os.WriteFile(ca.certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca.keyFile, []byte(ca.keyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	return ca
}

// endpointRig is a daemon with the direct listener (ca's leaf) and a loopback relay it is
// connected to, plus a paired owner device.
type endpointRig struct {
	rig       *harness.Rig
	owner     *harness.Device
	direct    *direct.Server
	relayBase string
}

func startEndpointRig(t *testing.T, ca testCA) endpointRig {
	t.Helper()
	hs := httptest.NewServer(relay.New(relay.Config{Logger: slog.New(slog.DiscardHandler)}))
	t.Cleanup(hs.Close)
	relayBase := "ws" + strings.TrimPrefix(hs.URL, "http")
	cfg := ca.tlsConfig()
	cfg["relay_url"] = relayBase
	rig := harness.Start(t, harness.Options{Modules: directModules(t, cfg, "127.0.0.1:0", true)})
	rig.Secrets.Add(t, "tls key", ca.keyPEM)
	er := endpointRig{rig: rig, owner: rig.PairOwner(t), direct: directServer(t, rig), relayBase: relayBase}
	waitRelayOnline(t, relayBase+"/v1/client/"+rig.Server.ID())
	return er
}

// waitRelayOnline probes the relay pipe until the daemon accepts one (the relay allows 20
// attempts a minute, so probes are spaced).
func waitRelayOnline(t *testing.T, pipeURL string) {
	t.Helper()
	deadline := time.Now().Add(harness.Wait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
		s, _, err := client.RelayDialer{}.Dial(ctx, pipeURL)
		cancel()
		if err == nil {
			_ = s.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the daemon never came online at the relay: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// dial connects the owner through an EndpointPolicy over eps on fk.
func (er endpointRig) dial(t *testing.T, eps []client.Endpoint, fk *clock.Fake, roots *x509.CertPool) (*client.Client, <-chan client.EndpointResult, error) {
	t.Helper()
	results := make(chan client.EndpointResult, 16)
	p := client.NewEndpointPolicy(client.EndpointConfig{
		Endpoints: eps, RootCAs: roots, Clock: fk,
		OnResult: func(r client.EndpointResult) { results <- r },
	})
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	c, err := client.Dial(ctx, client.Config{
		Static: er.owner.Key, ServerStatic: er.rig.Server.NoisePublic(), ServerID: er.rig.Server.ID(),
		DeviceID: er.owner.DeviceID, AppVersion: "1.0.0", Dialer: p, Clock: fk, Logger: er.rig.Logs.Logger(),
	})
	if err == nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, results, err
}

func nextResult(t *testing.T, results <-chan client.EndpointResult) client.EndpointResult {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(harness.Wait):
		t.Fatal("no OnResult from the endpoint policy")
		return client.EndpointResult{}
	}
}

// linkEventually waits (real time) until server.status answers on c and checks its link.
func linkEventually(t *testing.T, c *client.Client, want string) {
	t.Helper()
	deadline := time.Now().Add(harness.Wait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		raw, err := c.Call(ctx, "server.status", map[string]any{}, nil)
		cancel()
		if err == nil {
			var st struct {
				Link string `json:"link"`
			}
			if err := json.Unmarshal(raw, &st); err != nil {
				t.Fatalf("server.status result: %v", err)
			}
			if st.Link != want {
				t.Fatalf("server.status.link = %q, want %q", st.Link, want)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("server.status never answered on the reconnected client: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// holdProxy forwards TCP to upstream; once hold is set it accepts new connections and
// never answers them (a blackholed endpoint).
type holdProxy struct {
	ln       net.Listener
	upstream string
	hold     atomic.Bool
	held     atomic.Int32
	mu       sync.Mutex
	conns    []net.Conn
	wg       sync.WaitGroup
}

func newHoldProxy(t *testing.T, upstream string) *holdProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &holdProxy{ln: ln, upstream: upstream}
	p.wg.Go(p.accept)
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
	return p
}

func (p *holdProxy) track(c net.Conn) {
	p.mu.Lock()
	p.conns = append(p.conns, c)
	p.mu.Unlock()
}

func (p *holdProxy) accept() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.track(c)
		if p.hold.Load() {
			p.held.Add(1)
			continue
		}
		up, err := net.Dial("tcp", p.upstream)
		if err != nil {
			_ = c.Close()
			continue
		}
		p.track(up)
		pipe := func(dst, src net.Conn) {
			_, _ = io.Copy(dst, src)
			_ = dst.Close()
			_ = src.Close()
		}
		p.wg.Go(func() { pipe(up, c) })
		p.wg.Go(func() { pipe(c, up) })
	}
}

// F-04 AC2: connected directly, the direct listener stops and its address goes silent;
// the client's redial falls back to the relay within 5 s on the injected clock.
func TestF04_A2_directUnreachableFallsBackToRelayWithin5s(t *testing.T) {
	if client.DirectAttemptTimeout <= 0 || client.DirectAttemptTimeout >= 5*time.Second {
		t.Fatalf("DirectAttemptTimeout = %v, want above 0 and under the 5 s fallback budget", client.DirectAttemptTimeout)
	}
	ca := newCA(t)
	er := startEndpointRig(t, ca)
	px := newHoldProxy(t, er.direct.Addr().String())
	eps, err := client.Endpoints("wss://"+px.ln.Addr().String(), []string{er.relayBase}, er.rig.Server.ID())
	if err != nil {
		t.Fatalf("Endpoints: %v", err)
	}
	fk := clock.NewFake(time.Now())
	c, results, err := er.dial(t, eps, fk, ca.pool)
	if err != nil {
		t.Fatalf("first dial: %v", err)
	}
	if r := nextResult(t, results); r.Link != conn.LinkDirect || r.DirectErr != nil {
		t.Fatalf("first connect = {%v, %v}, want direct", r.Link, r.DirectErr)
	}
	linkEventually(t, c, "direct")

	px.hold.Store(true)
	if err := er.direct.Close(); err != nil {
		t.Fatalf("stop the direct listener: %v", err)
	}
	deadline := time.Now().Add(harness.Wait)
	for px.held.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the client never retried the direct endpoint after the drop")
		}
		time.Sleep(5 * time.Millisecond)
	}
	var r client.EndpointResult
	got := false
	for moved := time.Duration(0); moved < 5*time.Second && !got; moved += 100 * time.Millisecond {
		select {
		case r = <-results:
			got = true
		case <-time.After(20 * time.Millisecond):
			fk.Advance(100 * time.Millisecond)
		}
	}
	if !got {
		r = nextResult(t, results) // real time only: the injected clock stays within 5 s
	}
	if r.Link != conn.LinkRelay || r.DirectErr == nil {
		t.Fatalf("reconnect = {%v, %v}, want the relay with the direct failure", r.Link, r.DirectErr)
	}
	linkEventually(t, c, "relay")
}

// relayUsedWithCertError: a daemon whose direct certificate is bad for the client; the
// connection goes through the relay and the typed certificate error reaches the caller.
func relayUsedWithCertError(t *testing.T, ca testCA, want client.CertReason) {
	t.Helper()
	er := startEndpointRig(t, ca)
	eps, err := client.Endpoints("wss://"+er.direct.Addr().String(), []string{er.relayBase}, er.rig.Server.ID())
	if err != nil {
		t.Fatalf("Endpoints: %v", err)
	}
	c, results, err := er.dial(t, eps, clock.NewFake(time.Now()), ca.pool)
	if err != nil {
		t.Fatalf("dial: %v, want the relay used", err)
	}
	r := nextResult(t, results)
	var ce *client.CertError
	if r.Link != conn.LinkRelay || !errors.As(r.DirectErr, &ce) {
		t.Fatalf("connect = {%v, %v}, want the relay and a *client.CertError", r.Link, r.DirectErr)
	}
	if ce.Reason != want {
		t.Errorf("CertError.Reason = %v, want %v", ce.Reason, want)
	}
	linkEventually(t, c, "relay")
}

// F-04 AC3: an expired direct certificate is refused, the relay is used, Expired is shown.
func TestF04_A3_expiredCertRefusedRelayUsed(t *testing.T) {
	ca := newCAWith(t, func(l *x509.Certificate) {
		l.NotBefore, l.NotAfter = time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour)
	})
	relayUsedWithCertError(t, ca, client.CertExpired)
}

// F-04 AC3: a certificate for another host is refused, the relay is used, WrongHost is shown.
func TestF04_A3_wrongHostCertRefusedRelayUsed(t *testing.T) {
	ca := newCAWith(t, func(l *x509.Certificate) {
		l.Subject.CommonName, l.DNSNames, l.IPAddresses = "other.example.invalid", []string{"other.example.invalid"}, nil
	})
	relayUsedWithCertError(t, ca, client.CertWrongHost)
}
