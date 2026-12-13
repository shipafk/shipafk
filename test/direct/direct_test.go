//go:build integration

package direct_test

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/transport/direct"
	"github.com/shipafk/shipafk/internal/transport/relay"
	"github.com/shipafk/shipafk/test/harness"
)

// F-04 AC1: with --tls-cert/--tls-key and a certificate the app trusts, a direct
// connection reports server.status.link "direct" and the relay records no bytes for the
// server (its control socket is up; control keepalive is not counted).
func TestF04_A1_directConnectionLinkDirectAndZeroRelayBytes(t *testing.T) {
	ca := newCA(t)
	rs := relay.New(relay.Config{Logger: slog.New(slog.DiscardHandler)})
	hs := httptest.NewServer(rs)
	t.Cleanup(hs.Close)
	cfg := ca.tlsConfig()
	cfg["relay_url"] = "ws" + strings.TrimPrefix(hs.URL, "http")
	rig := harness.Start(t, harness.Options{Modules: directModules(t, cfg, "127.0.0.1:0", true)})
	rig.Secrets.Add(t, "tls key", ca.keyPEM)
	owner := rig.PairOwner(t)

	url := fmt.Sprintf("wss://%s/v1/client", directServer(t, rig).Addr())
	c, err := dialAs(t, rig, url, tlsDialer{ca.pool}, owner, rig.Server.NoisePublic(), rig.Server.ID())
	if err != nil {
		t.Fatalf("direct dial: %v", err)
	}
	if got := statusLink(t, c); got != "direct" {
		t.Errorf("server.status.link = %q, want direct", got)
	}
	if n := rs.MonthBytes(rig.Server.ID()); n != 0 {
		t.Errorf("relay recorded %d bytes for the server, want 0", n)
	}
}

// F-04 edge case: the Noise session runs in direct mode too, so a server with a valid TLS
// certificate but another Noise key fails the handshake and no RPC runs.
func TestF04_edge_impostorWithValidTlsCertFailsNoiseHandshake(t *testing.T) {
	ca := newCA(t)
	genuine := harness.Start(t, harness.Options{})
	owner := genuine.PairOwner(t)
	imp := harness.Start(t, harness.Options{Modules: directModules(t, ca.tlsConfig(), "127.0.0.1:0", false)})
	imp.Secrets.Add(t, "tls key", ca.keyPEM)
	addr := directServer(t, imp).Addr().String()

	tc, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: ca.pool, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("the impostor's certificate is not valid for the client: %v", err)
	}
	_ = tc.Close()

	c, err := dialAs(t, imp, "wss://"+addr+"/v1/client", tlsDialer{ca.pool}, owner, genuine.Server.NoisePublic(), genuine.Server.ID())
	if err == nil {
		_ = c.Close()
		t.Fatal("the Noise handshake with an impostor holding a valid certificate succeeded")
	}
	var ua x509.UnknownAuthorityError
	var he x509.HostnameError
	if errors.As(err, &ua) || errors.As(err, &he) {
		t.Fatalf("dial failed at TLS (%v), want TLS to pass and Noise to fail", err)
	}
	var devices int
	if err := imp.DB.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&devices); err != nil {
		t.Fatalf("count devices: %v", err)
	}
	if devices != 0 {
		t.Errorf("impostor has %d devices after the failed handshake, want 0", devices)
	}
}

// DIRECT-MODE: the listener refuses TLS below 1.2 and serves 1.2 or later.
func TestF04_A1_tlsMinVersionSet(t *testing.T) {
	ca := newCA(t)
	rig := harness.Start(t, harness.Options{Modules: directModules(t, ca.tlsConfig(), "127.0.0.1:0", false)})
	rig.Secrets.Add(t, "tls key", ca.keyPEM)
	addr := directServer(t, rig).Addr().String()
	if tc, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: ca.pool, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}); err == nil {
		_ = tc.Close()
		t.Error("a TLS 1.1 handshake succeeded, want it refused")
	}
	tc, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: ca.pool, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("TLS 1.2+ handshake: %v", err)
	}
	defer tc.Close()
	if v := tc.ConnectionState().Version; v < tls.VersionTLS12 {
		t.Errorf("negotiated %#x, want at least TLS 1.2", v)
	}
}

// DIRECT-MODE: --behind-proxy listens on 127.0.0.1:<behind_proxy_port> only, even when a
// listen address is provided, and serves plain WebSockets reported as direct.
func TestF04_A1_behindProxyBindsLoopbackOnly(t *testing.T) {
	port := freePort(t)
	rig := harness.Start(t, harness.Options{Modules: directModules(t, map[string]any{"behind_proxy": true, "behind_proxy_port": port}, "0.0.0.0:0", false)})
	a, ok := directServer(t, rig).Addr().(*net.TCPAddr)
	if !ok || !a.IP.Equal(net.IPv4(127, 0, 0, 1)) || a.Port != port {
		t.Fatalf("bound to %v, want 127.0.0.1:%d", directServer(t, rig).Addr(), port)
	}
	owner := rig.PairOwner(t)
	c, err := dialAs(t, rig, fmt.Sprintf("ws://127.0.0.1:%d/v1/client", port), nil, owner, rig.Server.NoisePublic(), rig.Server.ID())
	if err != nil {
		t.Fatalf("dial behind proxy: %v", err)
	}
	if got := statusLink(t, c); got != "direct" {
		t.Errorf("server.status.link = %q, want direct", got)
	}
}

// F-04 Behavior: direct mode is opt-in. With no direct key in config.json the direct
// module binds nothing and provides no started listener (relay only).
func TestF04_A1_noDirectKeysStartsNoListener(t *testing.T) {
	rig := harness.Start(t, harness.Options{Modules: directModules(t, map[string]any{"relay_url": ""}, "127.0.0.1:0", false)})
	if s, ok := daemon.Lookup[*direct.Server](rig.Deps); ok && s != nil && s.Addr() != nil {
		t.Errorf("a direct listener runs on %v without any direct key", s.Addr())
	}
}
