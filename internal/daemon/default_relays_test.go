package daemon_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	_ "unsafe" // for go:linkname

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/transport/relay"
)

// F03.3: a server without a relay setting uses both default relays. Their addresses are
// constants, so the test leaves them as they are and points the dialer of relayclient at two
// loopback relays: each default host reaches its own one and nothing else can be dialled.

// relayHTTP is the client whose transport relayclient copies for every relay it dials. It is
// linked here so that only the test binary can reach it.
//
//go:linkname relayHTTP github.com/shipafk/shipafk/internal/transport/relayclient.httpClient
var relayHTTP *http.Client

// lockedLog is a log that is read while its writer still runs.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) count(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), msg)
}

// loopbackDefaultRelays starts one TLS relay on loopback for each default relay, sends the
// dials for its host there until the test ends, and returns their logs in the same order.
// Call it before the daemon starts, so that the daemon has stopped when it is undone.
func loopbackDefaultRelays(t *testing.T) []*lockedLog {
	t.Helper()
	orig := relayHTTP.Transport
	t.Cleanup(func() { relayHTTP.Transport = orig })

	var logs []*lockedLog
	addrs := map[string]string{}
	roots := x509.NewCertPool()
	for _, raw := range config.DefaultRelays() {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		log := &lockedLog{}
		hs := httptest.NewTLSServer(relay.New(relay.Config{Logger: slog.New(slog.NewTextHandler(log, nil))}))
		t.Cleanup(hs.Close)
		roots.AddCert(hs.Certificate())
		addrs[net.JoinHostPort(u.Hostname(), "443")] = hs.Listener.Addr().String()
		logs = append(logs, log)
	}
	relayHTTP.Transport = &http.Transport{
		// The certificate of httptest names example.com, not the brand hosts.
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: "example.com"},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			to, ok := addrs[addr]
			if !ok {
				return nil, errors.New("the test dials only its loopback relays")
			}
			return (&net.Dialer{}).DialContext(ctx, network, to)
		},
	}
	return logs
}

func TestF03_A3_noRelaySettingUsesBothDefaultRelays(t *testing.T) {
	for _, c := range []struct{ name, config string }{
		{"no config.json", ""},
		{"config.json without relay_url", `{}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			useMasterKey(t, newMasterKey(t))
			home := shortHome(t)
			for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_DATA_HOME": "", "LOCALAPPDATA": ""} {
				t.Setenv(k, v)
			}
			l := platform.Paths(runtime.GOOS, os.Getenv, home)
			if err := os.MkdirAll(l.Data, 0o700); err != nil {
				t.Fatal(err)
			}
			if c.config != "" {
				if err := os.WriteFile(l.Config, []byte(c.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			relays := loopbackDefaultRelays(t)
			stop := sync.OnceValue(startDaemon(t, coreOpts(l), []daemon.Module{
				coreModule(t), auditModule(t), memberModule(t),
				moduleAt(t, daemon.OrderCtl, "the ctl module of wire_ctl.go"),
				moduleAt(t, daemon.OrderPair, "the pair module of wire_pair.go"),
				moduleAt(t, daemon.OrderRelay, "the relay module of wire_relay.go"),
			}))
			t.Cleanup(func() { _ = stop() })

			deadline := time.Now().Add(wait)
			for i, r := range relays {
				for r.count("relay: control socket up") == 0 {
					if time.Now().After(deadline) {
						t.Fatalf("default relay %d got no control socket from the daemon", i+1)
					}
					time.Sleep(20 * time.Millisecond)
				}
			}

			p := (&pairCLIRig{}).pair(t)
			if want := []string{brand.DefaultRelayURL, brand.SecondRelayURL}; !slices.Equal(p.info.Relays, want) {
				t.Errorf("the pairing string lists relays %q, want %q in order", p.info.Relays, want)
			}

			if err := stop(); err != nil {
				t.Fatalf("daemon stop: %v", err)
			}
			for i, r := range relays {
				if up, again := r.count("relay: control socket up"), r.count("relay: control socket replaced"); up != 1 || again != 0 {
					t.Errorf("default relay %d: control socket up %d, replaced %d; want 1 and 0", i+1, up, again)
				}
			}
		})
	}
}
