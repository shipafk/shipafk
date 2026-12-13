package direct_test

import (
	"errors"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/transport/direct"
)

// D-57 (b): direct_domain with certificate files names only the public host; the
// listener serves the files and runs no ACME.
func TestF04_A1_domainWithCertFilesUsesFilesNotACME(t *testing.T) {
	cert, key := newPair(t, 7).files(t, t.TempDir(), time.Now())
	s := mustNew(t, direct.Config{Domain: "direct.example.invalid", CertFile: cert, KeyFile: key, Addr: "127.0.0.1:0", Serve: holdServe(nil)})
	if s.Manager() != nil {
		t.Error("an ACME manager exists although certificate files are configured")
	}
	if got := served(t, s.TLSConfig()); got != 7 {
		t.Errorf("served certificate serial %d, want the file's 7", got)
	}
}

// D-57 (b): behind a proxy direct_domain names only the public host: no TLS, no ACME.
func TestF04_A1_behindProxyWithDomainHasNoTLSAndNoACME(t *testing.T) {
	s := mustNew(t, direct.Config{BehindProxy: true, ProxyPort: freePort(t), Domain: "direct.example.invalid", Serve: holdServe(nil)})
	if s.TLSConfig() != nil || s.Manager() != nil {
		t.Errorf("behind a proxy: TLSConfig %v, Manager %v; want both nil (the proxy terminates TLS)", s.TLSConfig() != nil, s.Manager() != nil)
	}
}

// D-57: no mode, a certificate without its key (or the reverse), behind_proxy with
// certificate files, and a proxy port outside 1..65535 are configuration errors.
func TestF04_A1_newRejectsMissingOrConflictingModes(t *testing.T) {
	cert, key := newPair(t, 1).files(t, t.TempDir(), time.Now())
	cases := map[string]direct.Config{
		"no mode":                 {Serve: holdServe(nil)},
		"certificate without key": {CertFile: cert, Addr: "127.0.0.1:0", Serve: holdServe(nil)},
		"key without certificate": {KeyFile: key, Addr: "127.0.0.1:0", Serve: holdServe(nil)},
		"proxy with certificates": {BehindProxy: true, ProxyPort: 8443, CertFile: cert, KeyFile: key, Serve: holdServe(nil)},
		"proxy port zero":         {BehindProxy: true, ProxyPort: 0, Serve: holdServe(nil)},
		"proxy port above range":  {BehindProxy: true, ProxyPort: 65536, Serve: holdServe(nil)},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			s, err := direct.New(cfg)
			if err == nil {
				_ = s.Close()
				t.Fatal("New succeeded, want a configuration error")
			}
			if errors.Is(err, direct.ErrNotImplemented) {
				t.Fatalf("New = %v, want a configuration error", err)
			}
		})
	}
}

// DIRECT-MODE and the S51 brief: both TLS modes listen on :443 unless a listen address is
// provided; behind a proxy the address is always 127.0.0.1:<port>. The listen call is
// captured, so nothing binds 443.
func TestF04_A1_listenAddressPerMode(t *testing.T) {
	cert, key := newPair(t, 1).files(t, t.TempDir(), time.Now())
	port := freePort(t)
	cases := []struct {
		name string
		cfg  direct.Config
		want string
	}{
		{"acme", direct.Config{Domain: "direct.example.invalid", CacheDir: filepath.Join(t.TempDir(), "certs")}, ":443"},
		{"tls files", direct.Config{CertFile: cert, KeyFile: key}, ":443"},
		{"behind proxy ignores Addr", direct.Config{BehindProxy: true, ProxyPort: port, Addr: "0.0.0.0:443"}, "127.0.0.1:" + strconv.Itoa(port)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			tc.cfg.Serve = holdServe(nil)
			tc.cfg.Listen = func(network, address string) (net.Listener, error) {
				mu.Lock()
				got = append(got, network+" "+address)
				mu.Unlock()
				return net.Listen("tcp", "127.0.0.1:0")
			}
			mustStart(t, mustNew(t, tc.cfg))
			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 || got[0] != "tcp "+tc.want {
				t.Errorf("listen calls %q, want exactly [\"tcp %s\"]", got, tc.want)
			}
		})
	}
}
