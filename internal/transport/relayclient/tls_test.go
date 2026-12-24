package relayclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// SPEC 8.3: the connection to a relay uses TLS 1.2 or newer. Both clients that dial a relay
// are tried against a server on loopback: the one of Dial and the paced one of the daemon.
// Each is the production client with one addition, the certificate of that server.

const tlsWait = 10 * time.Second

// tlsRelay is a loopback WebSocket server that speaks the TLS versions lowest to highest. It
// keeps the version of the last request that arrived, 0 before the first.
func tlsRelay(t *testing.T, lowest, highest uint16) (*httptest.Server, *atomic.Uint32) {
	t.Helper()
	version := &atomic.Uint32{}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version.Store(uint32(r.TLS.Version))
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = ws.CloseNow()
	}))
	s.TLS = &tls.Config{MinVersion: lowest, MaxVersion: highest}
	s.Config.ErrorLog = log.New(io.Discard, "", 0) // a refused handshake is expected here
	s.StartTLS()
	t.Cleanup(s.Close)
	return s, version
}

// trusting is hc with the certificate of s added to its roots and nothing else changed.
func trusting(t *testing.T, hc *http.Client, s *httptest.Server) *http.Client {
	t.Helper()
	tr := hc.Transport.(*http.Transport).Clone()
	if tr.TLSClientConfig == nil {
		t.Fatal("the relay client has no TLS configuration")
	}
	tr.TLSClientConfig.RootCAs = x509.NewCertPool()
	tr.TLSClientConfig.RootCAs.AddCert(s.Certificate())
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func relayClients() map[string]*http.Client {
	return map[string]*http.Client{
		"Dial":              httpClient,
		"the daemon's dial": pacedHTTP(slog.New(slog.DiscardHandler)),
	}
}

func wss(s *httptest.Server) string { return "wss" + strings.TrimPrefix(s.URL, "https") }

func TestF37_relayClientRefusesAServerWithTLS11AtMost(t *testing.T) {
	s, version := tlsRelay(t, tls.VersionTLS10, tls.VersionTLS11)
	ctx, cancel := context.WithTimeout(context.Background(), tlsWait)
	defer cancel()

	// A client that allows TLS 1.1 gets through, so the refusals below are about the version.
	old := trusting(t, httpClient, s)
	old.Transport.(*http.Transport).TLSClientConfig.MinVersion = tls.VersionTLS10
	ws, err := dial(ctx, wss(s), old)
	if err != nil {
		t.Fatalf("a client that allows TLS 1.1 does not reach the server: %v", errors.Unwrap(err))
	}
	_ = ws.CloseNow()
	version.Store(0)

	for name, hc := range relayClients() {
		ws, err := dial(ctx, wss(s), trusting(t, hc, s))
		if err == nil {
			_ = ws.CloseNow()
			t.Errorf("%s: a server with TLS 1.1 at most was accepted", name)
			continue
		}
		if cause := errors.Unwrap(err); cause == nil || !strings.Contains(cause.Error(), "protocol version") {
			t.Errorf("%s: refused with %v, want the protocol version as the cause", name, cause)
		}
	}
	if v := version.Load(); v != 0 {
		t.Errorf("a request arrived over %s", tls.VersionName(uint16(v)))
	}
}

func TestF37_relayClientAcceptsAServerWithTLS12(t *testing.T) {
	s, version := tlsRelay(t, tls.VersionTLS12, tls.VersionTLS12)
	ctx, cancel := context.WithTimeout(context.Background(), tlsWait)
	defer cancel()

	for name, hc := range relayClients() {
		version.Store(0)
		ws, err := dial(ctx, wss(s), trusting(t, hc, s))
		if err != nil {
			t.Errorf("%s: a server with TLS 1.2 was refused: %v", name, errors.Unwrap(err))
			continue
		}
		_ = ws.CloseNow()
		if v := uint16(version.Load()); v != tls.VersionTLS12 {
			t.Errorf("%s: the request arrived over %s, want TLS 1.2", name, tls.VersionName(v))
		}
	}
}
