// Package direct is the daemon's direct endpoint (F-04): GET /v1/client on its own
// listener, with an ACME certificate (autocert), certificate files, or plain HTTP on
// loopback behind a reverse proxy. TLS only protects the transport; the Noise session that
// follows authenticates the server, so a mis-issued certificate cannot impersonate it.
package direct

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/pace"
)

// MaxPending is the pre-handshake cap: connections accepted but not yet handed to Serve.
const MaxPending = 64

// ReloadInterval is how often the certificate files are checked for a change.
const ReloadInterval = time.Minute

const (
	handshakeTimeout = 10 * time.Second // TLS handshake and request headers
	requestTimeout   = 15 * time.Second // whole upgrade request, read and write
	maxHeaderBytes   = 8 << 10
	clientPath       = "/v1/client"
)

// ListenAddr is an optional daemon service (daemon.Provide) that replaces the :443 of the
// two TLS modes; tests provide a loopback address. Behind a proxy it is ignored.
type ListenAddr string

// Config configures the direct listener. Exactly one mode: Domain (ACME), CertFile and
// KeyFile, or BehindProxy (Domain may then name the public host).
type Config struct {
	Domain           string // direct_domain
	ACMEDirectoryURL string // acme_directory_url; empty means Let's Encrypt production
	CacheDir         string // <data>/certs, created 0700
	CertFile         string // tls_cert_file
	KeyFile          string // tls_key_file
	BehindProxy      bool   // behind_proxy
	ProxyPort        int    // behind_proxy_port
	// Addr overrides :443 in the TLS modes; behind a proxy the address is always
	// 127.0.0.1:<ProxyPort>.
	Addr string
	// Listen opens the listener; nil means net.Listen.
	Listen func(network, address string) (net.Listener, error)
	// Serve takes each upgraded socket of GET /v1/client.
	Serve  func(ctx context.Context, sock *conn.Socket) error
	Clock  clock.Clock  // nil: clock.Real
	Logger *slog.Logger // nil: slog.Default()
}

// Server is one direct listener.
type Server struct {
	cfg    Config
	addr   string
	tlsCfg *tls.Config
	mgr    *autocert.Manager

	mu     sync.Mutex
	ln     net.Listener
	hs     *http.Server
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
	wg     sync.WaitGroup // the accept loop and every served socket
}

// New validates cfg and prepares the TLS configuration; it binds nothing.
func New(cfg Config) (*Server, error) {
	if cfg.Serve == nil {
		return nil, errors.New("direct: no Serve function")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Listen == nil {
		cfg.Listen = net.Listen
	}
	s := &Server{cfg: cfg, addr: cfg.Addr}
	if s.addr == "" {
		s.addr = ":443"
	}
	switch {
	case (cfg.CertFile == "") != (cfg.KeyFile == ""):
		return nil, errors.New("direct: the certificate file and the key file come as a pair")
	case cfg.BehindProxy && cfg.CertFile != "":
		return nil, errors.New("direct: certificate files cannot be used behind a proxy: the proxy terminates TLS")
	case cfg.BehindProxy:
		if cfg.ProxyPort < 1 || cfg.ProxyPort > 65535 {
			return nil, fmt.Errorf("direct: proxy port %d is outside 1..65535", cfg.ProxyPort)
		}
		s.addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.ProxyPort)) // loopback only, whatever Addr says
	case cfg.CertFile != "":
		c, err := loadCertFiles(cfg.CertFile, cfg.KeyFile, cfg.Clock, cfg.Logger)
		if err != nil {
			return nil, err
		}
		s.tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: c.get, NextProtos: []string{"http/1.1"}}
	case cfg.Domain != "":
		if err := s.newManager(); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("direct: no mode: set a domain, certificate files or behind-proxy")
	}
	return s, nil
}

// newManager prepares ACME through tls-alpn-01 on the listener itself, for the one domain.
func (s *Server) newManager() error {
	if s.cfg.CacheDir == "" {
		return errors.New("direct: no certificate cache directory")
	}
	if err := os.MkdirAll(s.cfg.CacheDir, 0o700); err != nil {
		return fmt.Errorf("direct: certificate cache: %w", err)
	}
	if err := os.Chmod(s.cfg.CacheDir, 0o700); err != nil {
		return fmt.Errorf("direct: certificate cache: %w", err)
	}
	dir := s.cfg.ACMEDirectoryURL
	if dir == "" {
		dir = acme.LetsEncryptURL
	}
	s.mgr = &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		Cache:      autocert.DirCache(s.cfg.CacheDir),
		HostPolicy: autocert.HostWhitelist(s.cfg.Domain),
		Client:     &acme.Client{DirectoryURL: dir},
	}
	s.tlsCfg = s.mgr.TLSConfig()
	s.tlsCfg.MinVersion = tls.VersionTLS12
	s.tlsCfg.NextProtos = []string{"http/1.1", acme.ALPNProto} // no h2: the WebSocket upgrade is HTTP/1.1
	return nil
}

// Start binds the listener and serves in the background.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil || s.closed {
		return errors.New("direct: already started or closed")
	}
	ln, err := s.cfg.Listen("tcp", s.addr)
	if err != nil {
		if runtime.GOOS == "linux" && errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("direct: listen on %s: permission denied; %s", s.addr, bindHint())
		}
		return fmt.Errorf("direct: listen on %s: %w", s.addr, err)
	}
	var l net.Listener = &limitListener{Listener: ln, log: s.cfg.Logger}
	if s.tlsCfg != nil {
		l = tls.NewListener(l, s.tlsCfg)
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.hs = &http.Server{
		Handler:           http.HandlerFunc(s.handle),
		ReadHeaderTimeout: handshakeTimeout,
		ReadTimeout:       requestTimeout,
		WriteTimeout:      requestTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c)
		},
		ErrorLog: slog.NewLogLogger(s.cfg.Logger.Handler(), slog.LevelDebug),
	}
	s.hs.SetKeepAlivesEnabled(false) // a request that is not an upgrade frees its slot at once
	s.ln = ln
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_ = s.hs.Serve(l)
	}()
	return nil
}

type connKey struct{}

// handle upgrades GET /v1/client and hands the socket to Serve; anything else is 404.
func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != clientPath || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	sock, err := conn.Accept(w, r)
	if err != nil {
		return // Accept has written the HTTP error
	}
	c, _ := r.Context().Value(connKey{}).(net.Conn)
	if c != nil {
		_ = c.SetDeadline(time.Time{}) // the HTTP timeouts end with the upgrade
		raw := c
		if tc, ok := c.(*tls.Conn); ok {
			raw = tc.NetConn()
		}
		if pc, ok := raw.(*pendingConn); ok {
			pc.release()
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = sock.Close()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	_ = s.cfg.Serve(s.ctx, sock)
}

// Addr is the bound address, nil before Start.
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return nil
	}
	return s.ln.Addr()
}

// TLSConfig is the listener's TLS configuration, nil behind a proxy.
func (s *Server) TLSConfig() *tls.Config { return s.tlsCfg }

// Manager is the ACME manager in the Domain mode, nil otherwise.
func (s *Server) Manager() *autocert.Manager { return s.mgr }

// Close stops the listener and ends every served socket.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	hs, cancel := s.hs, s.cancel
	s.mu.Unlock()
	if hs == nil {
		return nil
	}
	cancel()
	err := hs.Close()
	s.wg.Wait()
	return err
}

// limitListener refuses a connection at once while MaxPending accepted connections are not
// yet handed to Serve (TLS handshake and upgrade request still running), and paces every
// connection it keeps (D-62).
type limitListener struct {
	net.Listener
	log     *slog.Logger
	pending atomic.Int32
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.pending.Add(1) > MaxPending {
			l.pending.Add(-1)
			_ = c.Close()
			continue
		}
		return &pendingConn{Conn: pace.Wrap(c, l.log), l: l}, nil
	}
}

// pendingConn holds one pre-handshake slot until it is handed over or closed.
type pendingConn struct {
	net.Conn
	l    *limitListener
	once sync.Once
}

func (c *pendingConn) release() { c.once.Do(func() { c.l.pending.Add(-1) }) }

// NetConn is the accepted connection, as tls.Conn has it (pace unwraps both).
func (c *pendingConn) NetConn() net.Conn { return c.Conn }

func (c *pendingConn) Close() error {
	c.release()
	return c.Conn.Close()
}
