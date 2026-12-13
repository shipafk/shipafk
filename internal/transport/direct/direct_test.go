package direct_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/status/doctor"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/direct"
)

func mustNew(t *testing.T, cfg direct.Config) *direct.Server {
	t.Helper()
	s, err := direct.New(cfg)
	if err != nil {
		t.Fatalf("direct.New: %v", err)
	}
	return s
}

func mustStart(t *testing.T, s *direct.Server) {
	t.Helper()
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
}

// DIRECT-MODE: TLS MinVersion 1.2, set explicitly, and never InsecureSkipVerify, in both
// TLS modes.
func TestF04_A1_tlsMinVersionSet(t *testing.T) {
	cert, key := newPair(t, 1).files(t, t.TempDir(), time.Now())
	modes := map[string]direct.Config{
		"tls files": {CertFile: cert, KeyFile: key, Addr: "127.0.0.1:0", Serve: holdServe(nil)},
		"acme":      {Domain: "direct.example.invalid", CacheDir: filepath.Join(t.TempDir(), "certs"), Serve: holdServe(nil)},
	}
	for name, cfg := range modes {
		t.Run(name, func(t *testing.T) {
			c := mustNew(t, cfg).TLSConfig()
			if c == nil {
				t.Fatal("TLSConfig is nil in a TLS mode")
			}
			if c.MinVersion != tls.VersionTLS12 {
				t.Errorf("MinVersion = %#x, want TLS 1.2 (%#x) set explicitly", c.MinVersion, tls.VersionTLS12)
			}
			if c.InsecureSkipVerify {
				t.Error("InsecureSkipVerify is set")
			}
		})
	}
}

// DIRECT-MODE: autocert with tls-alpn-01, HostPolicy for the one domain, the cache in
// <data>/certs with mode 0700, the CA directory from acme_directory_url. No network.
func TestF04_A1_autocertManagerHostPolicyCacheDirAndDirectory(t *testing.T) {
	const domain, dirURL = "direct.example.invalid", "https://acme.example.invalid/directory"
	cache := filepath.Join(t.TempDir(), "certs")
	s := mustNew(t, direct.Config{Domain: domain, ACMEDirectoryURL: dirURL, CacheDir: cache, Serve: holdServe(nil)})
	m := s.Manager()
	if m == nil {
		t.Fatal("Manager is nil with direct_domain set")
	}
	ctx := context.Background()
	if m.HostPolicy == nil {
		t.Fatal("HostPolicy is nil: any host name would get a certificate")
	}
	if err := m.HostPolicy(ctx, domain); err != nil {
		t.Errorf("HostPolicy(%s) = %v, want nil", domain, err)
	}
	for _, other := range []string{"other.example.invalid", "sub." + domain, "localhost"} {
		if err := m.HostPolicy(ctx, other); err == nil {
			t.Errorf("HostPolicy(%s) = nil, want refused", other)
		}
	}
	if dc, ok := m.Cache.(autocert.DirCache); !ok || string(dc) != cache {
		t.Errorf("Cache = %#v, want autocert.DirCache(%q)", m.Cache, cache)
	}
	fi, err := os.Stat(cache)
	if err != nil || !fi.IsDir() {
		t.Fatalf("cache dir %s: %v", filepath.Base(cache), err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		t.Errorf("cache dir mode %04o, want 0700", fi.Mode().Perm())
	}
	if m.Prompt == nil {
		t.Error("Prompt is nil: the ACME terms are never accepted")
	}
	if m.Client == nil || m.Client.DirectoryURL != dirURL {
		t.Errorf("ACME client directory = %v, want %s", m.Client, dirURL)
	}
	c := s.TLSConfig()
	if c == nil || c.GetCertificate == nil {
		t.Fatal("TLS configuration does not take certificates from the manager")
	}
	if !slices.Contains(c.NextProtos, acme.ALPNProto) {
		t.Errorf("NextProtos = %v, want %q for tls-alpn-01", c.NextProtos, acme.ALPNProto)
	}
}

// D-54: an empty acme_directory_url means the production Let's Encrypt endpoint.
func TestF04_A1_autocertEmptyDirectoryMeansLetsEncrypt(t *testing.T) {
	s := mustNew(t, direct.Config{Domain: "direct.example.invalid", CacheDir: filepath.Join(t.TempDir(), "certs"), Serve: holdServe(nil)})
	m := s.Manager()
	if m == nil {
		t.Fatal("Manager is nil with direct_domain set")
	}
	if m.Client != nil && m.Client.DirectoryURL != "" && m.Client.DirectoryURL != acme.LetsEncryptURL {
		t.Errorf("directory = %q, want Let's Encrypt production", m.Client.DirectoryURL)
	}
}

// DIRECT-MODE: certificate files are re-read when they changed, checked at most once a
// minute on the injected clock.
func TestF04_A1_certFilesReloadedAtMostOncePerMinute(t *testing.T) {
	dir, start := t.TempDir(), time.Now()
	clk := clock.NewFake(start)
	cert, key := newPair(t, 1).files(t, dir, start)
	s := mustNew(t, direct.Config{CertFile: cert, KeyFile: key, Addr: "127.0.0.1:0", Clock: clk, Serve: holdServe(nil)})
	cfg := s.TLSConfig()
	if got := served(t, cfg); got != 1 {
		t.Fatalf("first certificate serial %d, want 1", got)
	}
	newPair(t, 2).files(t, dir, start.Add(2*time.Second))
	clk.Advance(30 * time.Second)
	if got := served(t, cfg); got != 1 {
		t.Errorf("after 30 s serial %d, want still 1 (checked at most once a minute)", got)
	}
	clk.Advance(direct.ReloadInterval)
	if !eventually(func() bool { return served(t, cfg) == 2 }) {
		t.Errorf("after %v the changed files are not served", direct.ReloadInterval+30*time.Second)
	}
}

// DIRECT-MODE: a failed reload keeps the old certificate and logs the error once, with
// no key bytes anywhere in the logs; a fixed file is picked up at the next check.
func TestF04_A1_certReloadFailureKeepsOldCertLogsOnceNoKeyBytes(t *testing.T) {
	dir, start := t.TempDir(), time.Now()
	clk := clock.NewFake(start)
	secrets := testkit.NewSecrets()
	logs := secrets.NewCapture()
	p1 := newPair(t, 1)
	secrets.Add(t, "tls key 1", string(p1.keyPEM))
	cert, key := p1.files(t, dir, start)
	s := mustNew(t, direct.Config{CertFile: cert, KeyFile: key, Addr: "127.0.0.1:0", Clock: clk, Logger: logs.Logger(), Serve: holdServe(nil)})
	cfg := s.TLSConfig()
	served(t, cfg)

	p2 := newPair(t, 2) // the new key lands, its certificate is broken
	secrets.Add(t, "tls key 2", string(p2.keyPEM))
	p2.files(t, dir, start.Add(2*time.Second))
	if err := os.WriteFile(cert, []byte("-----BEGIN CERTIFICATE-----\nbroken\n-----END CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(cert, start.Add(3*time.Second), start.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	for i := range 3 { // three checks of the same broken pair
		clk.Advance(direct.ReloadInterval + time.Second)
		time.Sleep(50 * time.Millisecond)
		if got := served(t, cfg); got != 1 {
			t.Fatalf("check %d: serial %d after a failed reload, want the old certificate 1", i+1, got)
		}
	}
	var failures int
	for _, line := range strings.Split(logs.Text(), "\n") {
		if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
			failures++
		}
	}
	logs.AssertNoSecrets(t)
	if failures != 1 {
		t.Errorf("%d warning or error lines for one failing certificate pair, want exactly 1", failures)
	}

	newPair(t, 3).files(t, dir, start.Add(5*time.Second))
	clk.Advance(direct.ReloadInterval + time.Second)
	if !eventually(func() bool { return served(t, cfg) == 3 }) {
		t.Error("a fixed certificate pair is not picked up at the next check")
	}
	logs.AssertNoSecrets(t)
}

// A missing or unreadable certificate pair fails New, and the error holds no key bytes.
func TestF04_A1_unreadableCertFilesFailNewWithoutKeyBytes(t *testing.T) {
	dir := t.TempDir()
	p := newPair(t, 1)
	secrets := testkit.NewSecrets()
	secrets.Add(t, "tls key", string(p.keyPEM))
	_, key := p.files(t, dir, time.Now())
	_, err := direct.New(direct.Config{CertFile: filepath.Join(dir, "missing.pem"), KeyFile: key, Addr: "127.0.0.1:0", Serve: holdServe(nil)})
	if err == nil || errors.Is(err, direct.ErrNotImplemented) {
		t.Fatalf("New with a missing certificate file = %v, want a load error", err)
	}
	secrets.AssertAbsent(t, "New error", []byte(err.Error()))
}

// DIRECT-MODE: behind a proxy the listener is plain HTTP on 127.0.0.1:<port> only, never
// 0.0.0.0, whatever Addr says.
func TestF04_A1_behindProxyBindsLoopbackOnly(t *testing.T) {
	port := freePort(t)
	s := mustNew(t, direct.Config{BehindProxy: true, ProxyPort: port, Addr: "0.0.0.0:0", Serve: holdServe(nil)})
	if s.TLSConfig() != nil {
		t.Error("TLSConfig is set behind a proxy; the proxy terminates TLS")
	}
	mustStart(t, s)
	a, ok := s.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("Addr = %v, want a TCP address", s.Addr())
	}
	if !a.IP.Equal(net.IPv4(127, 0, 0, 1)) || a.Port != port {
		t.Errorf("bound to %v, want 127.0.0.1:%d", a, port)
	}
}

// GET /v1/client over TLS from the certificate files hands the upgraded socket to Serve.
func TestF04_A1_tlsFilesServeHandsUpgradedSocketToServe(t *testing.T) {
	p := newPair(t, 1)
	cert, key := p.files(t, t.TempDir(), time.Now())
	got := make(chan struct{}, 1)
	s := mustNew(t, direct.Config{CertFile: cert, KeyFile: key, Addr: "127.0.0.1:0", Serve: holdServe(got)})
	mustStart(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: p.pool(), MinVersion: tls.VersionTLS12}}}
	ws, _, err := websocket.Dial(ctx, fmt.Sprintf("wss://%s/v1/client", s.Addr()), &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.CloseNow()
	select {
	case <-got:
	case <-ctx.Done():
		t.Fatal("Serve never got the upgraded socket")
	}
}

// Pre-handshake limits: at most MaxPending (64) connections that were accepted but not yet
// handed to Serve; the next one is refused at once (not left hanging), and a slot frees
// when a pending connection goes away.
func TestF04_A1_preHandshakeCap64RefusesTheRest(t *testing.T) {
	if direct.MaxPending != 64 {
		t.Fatalf("MaxPending = %d, want 64", direct.MaxPending)
	}
	s := mustNew(t, direct.Config{BehindProxy: true, ProxyPort: freePort(t), Serve: holdServe(nil)})
	mustStart(t, s)
	addr := s.Addr().String()
	idle := make([]net.Conn, 0, direct.MaxPending)
	defer func() {
		for _, c := range idle {
			c.Close()
		}
	}()
	for range direct.MaxPending {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("pending connection %d: %v", len(idle)+1, err)
		}
		idle = append(idle, c)
	}
	time.Sleep(200 * time.Millisecond) // let the server accept the 64
	extra, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err == nil {
		defer extra.Close()
		_ = extra.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = extra.Write([]byte("GET /v1/client HTTP/1.1\r\nHost: localhost\r\n\r\n"))
		_, rerr := extra.Read(make([]byte, 1))
		var ne net.Error
		if rerr == nil {
			t.Error("connection 65 was served, want it refused")
		} else if errors.As(rerr, &ne) && ne.Timeout() {
			t.Error("connection 65 hangs, want it refused at once")
		}
	}
	for _, c := range idle {
		c.Close()
	}
	idle = idle[:0]
	ok := eventually(func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		ws, _, err := websocket.Dial(ctx, "ws://"+addr+"/v1/client", nil)
		if err != nil {
			return false
		}
		ws.CloseNow()
		return true
	})
	if !ok {
		t.Error("no connection accepted after the pending ones went away")
	}
}

// DIRECT-MODE: doctor names the setcap and sysctl fixes when Linux keeps the daemon from
// binding 443; nothing to fix elsewhere, behind a proxy, or with the sysctl lowered.
func TestF04_A1_doctorLinux443Hint(t *testing.T) {
	read := func(v string) func(string) ([]byte, error) {
		return func(path string) ([]byte, error) {
			if path != "/proc/sys/net/ipv4/ip_unprivileged_port_start" {
				return nil, os.ErrNotExist
			}
			return []byte(v + "\n"), nil
		}
	}
	yes, no := func() bool { return true }, func() bool { return false }
	c := direct.Port443Check("linux", yes, read("1024"))
	if c.Name != direct.CheckPort443 || c.Run == nil {
		t.Fatalf("check = %q (run %v), want %q", c.Name, c.Run != nil, direct.CheckPort443)
	}
	r := c.Run(context.Background())
	if r.Level == doctor.OK {
		t.Errorf("linux, port start 1024, direct mode on 443: level ok, want a failure with a fix")
	}
	for _, want := range []string{"setcap", "cap_net_bind_service", "sysctl", "ip_unprivileged_port_start"} {
		if !strings.Contains(r.Fix, want) {
			t.Errorf("fix %q does not name %q", r.Fix, want)
		}
	}
	for name, ck := range map[string]doctor.Check{
		"sysctl lowered to 443": direct.Port443Check("linux", yes, read("443")),
		"sysctl lowered to 0":   direct.Port443Check("linux", yes, read("0")),
		"no listener on 443":    direct.Port443Check("linux", no, read("1024")),
		"not linux":             direct.Port443Check("darwin", yes, read("1024")),
	} {
		if got := ck.Run(context.Background()); got.Level != doctor.OK {
			t.Errorf("%s: level %v (%s), want ok", name, got.Level, got.Detail)
		}
	}
}
