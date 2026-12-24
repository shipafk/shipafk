package preview

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// Every test runs the service behind a real router and a real served connection; the
// app side is the Go reference client. Only the list of ports is a stand-in.

const (
	tunWait     = 10 * time.Second
	tunProjectA = "01J9ZX3K8Q4V7M2N5B6C1D0EAA"
	tunProjectB = "01J9ZX3K8Q4V7M2N5B6C1D0EBB"
)

type tunDevice struct {
	id, member string
	key        noise.Keypair
}

// tunCaller is a Viewer with access to both projects.
type tunCaller struct{ d *tunDevice }

func (tunCaller) Pairing() bool                { return false }
func (tunCaller) Role() rpc.Role               { return rpc.RoleViewer }
func (tunCaller) Revoked() bool                { return false }
func (c tunCaller) MemberID() string           { return c.d.member }
func (c tunCaller) DeviceID() string           { return c.d.id }
func (tunCaller) HasProjectAccess(string) bool { return true }

type tunDevices []*tunDevice

func (ds tunDevices) LookupNoiseKey(_ context.Context, pub []byte) (noise.Device, bool, error) {
	for _, d := range ds {
		if bytes.Equal(d.key.Public, pub) {
			return noise.Device{ID: d.id}, true, nil
		}
	}
	return noise.Device{}, false, nil
}

func (ds tunDevices) Caller(_ context.Context, deviceID string) (rpc.Caller, error) {
	for _, d := range ds {
		if d.id == deviceID {
			return tunCaller{d}, nil
		}
	}
	return nil, errors.New("unknown device")
}

type tunTokens struct{}

func (tunTokens) Redeem(context.Context, string) (noise.RejectCode, error) {
	return noise.CodePairTokenInvalid, nil
}

type tunFixture struct {
	t        *testing.T
	svc      *Service
	clk      *clock.Fake // of the service only
	sec      *testkit.Secrets
	log      *testkit.Capture
	devices  tunDevices
	server   noise.Keypair
	serverID string
	url      string
	served   chan error

	mu    sync.Mutex
	ports map[string][]Port
}

func tunKeypair(t *testing.T) noise.Keypair {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("X25519 key: %v", err)
	}
	return noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}
}

func newTunFixture(t *testing.T) *tunFixture {
	t.Helper()
	f := &tunFixture{t: t, clk: clock.NewFake(time.Now()), sec: testkit.NewSecrets(),
		served: make(chan error, 16), ports: map[string][]Port{}}
	f.log = f.sec.NewCapture()
	ids := id.NewGenerator(time.Now)
	for range 5 {
		f.devices = append(f.devices, &tunDevice{id: ids.ULID(), member: ids.ULID(), key: tunKeypair(t)})
	}
	f.server = tunKeypair(t)
	ident, err := identity.Generate()
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	f.serverID = ident.ID()

	features := feature.New([]string{"preview"}, f.log.Logger())
	f.svc, err = New(Config{DB: new(sql.DB), Clock: f.clk, IDs: id.NewGenerator(f.clk.Now),
		Logger: f.log.Logger(), Features: features, Grant: conn.Grant})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f.svc.tunnels.list = func(_ context.Context, projectID string) ([]Port, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.ports[projectID], nil
	}

	nr, err := noise.NewResponder(noise.ResponderConfig{Static: f.server, ServerID: f.serverID,
		Devices: f.devices, Tokens: tunTokens{}, Clock: clock.Real{}})
	if err != nil {
		t.Fatalf("noise.NewResponder: %v", err)
	}
	resp, err := conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: clock.Real{}, Logger: f.log.Logger()})
	if err != nil {
		t.Fatalf("conn.NewResponder: %v", err)
	}
	router := rpc.NewRouter(f.log.Logger())
	router.SetResolver("project_id", func(_ context.Context, projectID string) (rpc.Target, error) {
		return rpc.Target{ProjectID: projectID}, nil
	})
	router.Register("preview.dial", func(ctx context.Context, req *rpc.Request) (any, error) {
		var p struct {
			ProjectID string `json:"project_id"`
			Port      int    `json:"port"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		ref, err := f.svc.Dial(ctx, p.ProjectID, p.Port)
		if err != nil {
			return nil, err
		}
		return map[string]any{"tunnel": ref}, nil
	})
	reg := conn.NewRegistry(f.log.Logger())
	if err := reg.HandleChannel("tunnel", func(ctx context.Context, ch *conn.ServerChannel) {
		f.svc.Tunnel(ctx, ch)
	}); err != nil {
		t.Fatalf("HandleChannel: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sock, err := conn.Accept(w, r)
		if err != nil {
			f.served <- err
			return
		}
		f.served <- reg.Serve(ctx, sock, conn.LinkDirect, conn.ServeConfig{
			Responder: resp, Router: router, Callers: f.devices, Logger: f.log.Logger(),
		})
	}))
	t.Cleanup(hs.Close)
	t.Cleanup(cancel)
	t.Cleanup(func() { _ = f.svc.Close() })
	f.url = "ws" + strings.TrimPrefix(hs.URL, "http") + "/"
	return f
}

// show adds port to the list of the project.
func (f *tunFixture) show(projectID string, port int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ports[projectID] = append(f.ports[projectID], Port{Port: port, Source: "detected"})
}

// client connects device number n.
func (f *tunFixture) client(n int) *client.Client {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), tunWait)
	defer cancel()
	d := f.devices[n]
	c, err := client.Dial(ctx, client.Config{URL: f.url, Static: d.key, ServerStatic: f.server.Public,
		ServerID: f.serverID, DeviceID: d.id, AppVersion: "1.0.0", Logger: f.log.Logger()})
	if err != nil {
		f.t.Fatalf("client.Dial: %v", err)
	}
	f.t.Cleanup(func() { _ = c.Close() })
	return c
}

// tunDial calls preview.dial. It is safe off the test goroutine.
func tunDial(c *client.Client, projectID string, port int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tunWait)
	defer cancel()
	raw, err := c.Call(ctx, "preview.dial", map[string]any{"project_id": projectID, "port": port}, nil)
	if err != nil {
		return "", err
	}
	var out struct {
		Tunnel string `json:"tunnel"`
	}
	err = json.Unmarshal(raw, &out)
	return out.Tunnel, err
}

func tunOpenRef(t *testing.T, c *client.Client, ref string) *client.Channel {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), tunWait)
	defer cancel()
	ch, err := c.OpenChannel(ctx, "tunnel", ref)
	if err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	return ch
}

func tunOpen(t *testing.T, c *client.Client, port int) *client.Channel {
	t.Helper()
	ref, err := tunDial(c, tunProjectA, port)
	if err != nil {
		t.Fatalf("preview.dial: %v", err)
	}
	return tunOpenRef(t, c, ref)
}

func tunWrite(t *testing.T, ch *client.Channel, p string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), tunWait)
	defer cancel()
	if err := ch.Write(ctx, []byte(p)); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func tunExpect(t *testing.T, ch *client.Channel, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), tunWait)
	defer cancel()
	var got []byte
	for len(got) < len(want) {
		p, err := ch.Read(ctx)
		if err != nil {
			t.Fatalf("read after %d of %d bytes: %v", len(got), len(want), err)
		}
		got = append(got, p...)
	}
	if string(got) != want {
		t.Fatalf("read %q, want %q", got, want)
	}
}

// tunEnds waits for the end of the channel and fails unless it ends with want.
func tunEnds(t *testing.T, ch *client.Channel, want error, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), tunWait)
	defer cancel()
	p, err := ch.Read(ctx)
	if err == nil {
		t.Fatalf("%s: got %d bytes, want the end", what, len(p))
	}
	if !errors.Is(err, want) {
		t.Fatalf("%s: ended with %v, want %v", what, err, want)
	}
}

func tunRecv[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(tunWait):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func tunUntil(t *testing.T, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(tunWait)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func tunRefused(t *testing.T, err error, code, what string) *client.CallError {
	t.Helper()
	var ce *client.CallError
	if !errors.As(err, &ce) || ce.DataCode != code {
		t.Fatalf("%s: %v, want %s", what, err, code)
	}
	return ce
}

// tunServe runs a TCP server on addr that hands each connection to handle and closes it
// afterwards. Every finished connection is reported on the second result.
func tunServe(t *testing.T, addr string, handle func(*net.TCPConn)) (int, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen %s: %v", addr, err)
	}
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		conns []net.Conn
	)
	ended := make(chan struct{}, 512)
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			wg.Go(func() {
				handle(c.(*net.TCPConn))
				_ = c.Close()
				ended <- struct{}{}
			})
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return ln.Addr().(*net.TCPAddr).Port, ended
}

func tunEcho(c *net.TCPConn) { _, _ = io.Copy(c, c) }

// tunConn is a tunnel as a net.Conn, so that HTTP and WebSocket clients use it without a
// local listener.
type tunConn struct {
	ch     *client.Channel
	ctx    context.Context
	cancel context.CancelFunc
	rest   []byte
	once   sync.Once
}

func (c *tunConn) Read(p []byte) (int, error) {
	if len(c.rest) == 0 {
		b, err := c.ch.Read(c.ctx)
		if err != nil {
			return 0, err
		}
		c.rest = b
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

func (c *tunConn) Write(p []byte) (int, error) {
	if err := c.ch.Write(c.ctx, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *tunConn) Close() error {
	c.once.Do(func() {
		_ = c.ch.Close() // fails when the channel has already ended
		c.cancel()
	})
	return nil
}

func (*tunConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (*tunConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (*tunConn) SetDeadline(time.Time) error      { return nil }
func (*tunConn) SetReadDeadline(time.Time) error  { return nil }
func (*tunConn) SetWriteDeadline(time.Time) error { return nil }

// tunHTTP is an HTTP client whose every connection is a new tunnel to port.
func tunHTTP(t *testing.T, c *client.Client, port int) *http.Client {
	t.Helper()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		ref, err := tunDial(c, tunProjectA, port)
		if err != nil {
			return nil, err
		}
		ch, err := c.OpenChannel(ctx, "tunnel", ref)
		if err != nil {
			return nil, err
		}
		life, cancel := context.WithTimeout(context.Background(), tunWait)
		return &tunConn{ch: ch, ctx: life, cancel: cancel}, nil
	}}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func TestF25_A1_httpWebSocketAndEventStreamWork(t *testing.T) {
	f := newTunFixture(t)
	const events = 300 // about 600 KiB, more than twice a channel's credit
	line := "data: " + strings.Repeat("e", 2048)
	more := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "got %s", b)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		for {
			kind, msg, err := ws.Read(r.Context())
			if err != nil || ws.Write(r.Context(), kind, msg) != nil {
				return
			}
		}
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range events {
			if _, err := fmt.Fprintf(w, "%s\n\n", line); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			if i == 0 {
				select {
				case <-more:
				case <-r.Context().Done():
					return
				}
			}
		}
	})
	dev := httptest.NewServer(mux)
	t.Cleanup(dev.Close)
	port := dev.Listener.Addr().(*net.TCPAddr).Port
	f.show(tunProjectA, port)
	hc := tunHTTP(t, f.client(0), port)
	ctx, cancel := context.WithTimeout(context.Background(), tunWait)
	defer cancel()
	get := func(method, path, body string) *http.Response {
		req, err := http.NewRequestWithContext(ctx, method, dev.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res, err := hc.Do(req)
		if err != nil {
			t.Fatalf("%s %s through the tunnel: %v", method, path, err)
		}
		return res
	}

	secret := f.sec.Add(t, "request body", "tunnel-body-7f3a9c21")
	res := get(http.MethodPost, "/page", secret)
	b, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil || string(b) != "got "+secret {
		t.Fatalf("HTTP answer of %d bytes differs from the request (%v)", len(b), err)
	}

	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(dev.URL, "http")+"/ws", &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		t.Fatalf("WebSocket through the tunnel: %v", err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	for i := range 3 {
		want := "reload " + strconv.Itoa(i)
		if err := ws.Write(ctx, websocket.MessageText, []byte(want)); err != nil {
			t.Fatalf("WebSocket write: %v", err)
		}
		if _, got, err := ws.Read(ctx); err != nil || string(got) != want {
			t.Fatalf("WebSocket echo %q, %v; want %q", got, err, want)
		}
	}
	_ = ws.Close(websocket.StatusNormalClosure, "")

	res = get(http.MethodGet, "/events", "")
	defer func() { _ = res.Body.Close() }()
	sc := bufio.NewScanner(res.Body)
	n := 0
	for sc.Scan() {
		if sc.Text() == "" {
			continue
		}
		if sc.Text() != line {
			t.Fatalf("event %d arrived altered", n)
		}
		if n++; n == 1 {
			close(more) // the first event arrived while the stream was still open
		}
	}
	if sc.Err() != nil || n != events {
		t.Fatalf("%d events, %v; want %d", n, sc.Err(), events)
	}
	f.log.AssertNoSecrets(t)
}

// tunListeners counts the listening TCP sockets of this process, which is where the
// server side of the tunnel runs.
func tunListeners(t *testing.T) int {
	t.Helper()
	pid := strconv.Itoa(os.Getpid())
	run := func(name string, args ...string) []string {
		out, err := exec.Command(name, args...).Output()
		if err != nil && len(out) == 0 {
			t.Fatalf("%s: %v", name, err)
		}
		return strings.Split(string(out), "\n")
	}
	n := 0
	switch runtime.GOOS {
	case "linux":
		listening := map[string]bool{}
		for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
			b, err := os.ReadFile(table)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range strings.Split(string(b), "\n") {
				if v := strings.Fields(l); len(v) > 9 && v[3] == "0A" {
					listening["socket:["+v[9]+"]"] = true
				}
			}
		}
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		for _, fd := range fds {
			if target, err := os.Readlink("/proc/self/fd/" + fd.Name()); err == nil && listening[target] {
				n++
			}
		}
	case "windows":
		for _, l := range run("netstat", "-ano") {
			v := strings.Fields(l)
			if len(v) == 5 && v[0] == "TCP" && (v[2] == "0.0.0.0:0" || v[2] == "[::]:0") && v[4] == pid {
				n++
			}
		}
	default:
		for _, l := range run("lsof", "-nP", "-a", "-p", pid, "-iTCP", "-sTCP:LISTEN", "-Fn") {
			if strings.HasPrefix(l, "n") {
				n++
			}
		}
	}
	return n
}

func TestF25_A2_noListenerIsOpened(t *testing.T) {
	f := newTunFixture(t)
	port, ended := tunServe(t, "127.0.0.1:0", tunEcho)
	f.show(tunProjectA, port)
	c := f.client(0)

	before := tunListeners(t)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := tunListeners(t)
	_ = probe.Close()
	if seen != before+1 {
		t.Fatalf("the count saw %d listeners with one more open than %d", seen, before)
	}

	ch := tunOpen(t, c, port)
	tunWrite(t, ch, "ping")
	tunExpect(t, ch, "ping")
	if n := tunListeners(t); n != before {
		t.Fatalf("%d listening sockets with a tunnel open, %d before", n, before)
	}
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	tunRecv(t, ended, "the port's connection to end")
	tunEnds(t, ch, io.EOF, "closed tunnel")
	if n := tunListeners(t); n != before {
		t.Fatalf("%d listening sockets after the tunnel, %d before", n, before)
	}
}

func TestF25_A4_nothingListening(t *testing.T) {
	f := newTunFixture(t)
	c := f.client(0)
	_, err := tunDial(c, tunProjectA, 3000)
	ce := tunRefused(t, err, "not_found", "a port that is not listed")
	if ce.Message != "Nothing is listening on 3000." {
		t.Fatalf("message %q", ce.Message)
	}

	// Listed a moment ago, gone when the tunnel connects.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	f.show(tunProjectA, port)
	tunEnds(t, tunOpen(t, c, port), client.ErrChannelReset, "a port that stopped listening")
}

func TestF25_B_portOfAnotherProjectRefused(t *testing.T) {
	f := newTunFixture(t)
	port, _ := tunServe(t, "127.0.0.1:0", tunEcho)
	f.show(tunProjectB, port)
	c := f.client(0)
	_, err := tunDial(c, tunProjectA, port)
	tunRefused(t, err, "not_found", "a port of another project")
	if _, err := tunDial(c, tunProjectB, port); err != nil {
		t.Fatalf("the port's own project: %v", err)
	}
}

type tunStub struct {
	ref   string
	reset bool
}

func (*tunStub) Read([]byte) (int, error)    { return 0, io.EOF }
func (*tunStub) Write(p []byte) (int, error) { return len(p), nil }
func (*tunStub) Close() error                { return nil }
func (s *tunStub) Ref() string               { return s.ref }
func (s *tunStub) Reset() error              { s.reset = true; return nil }

func TestF25_B_idOpensOnce(t *testing.T) {
	f := newTunFixture(t)
	port, _ := tunServe(t, "127.0.0.1:0", tunEcho)
	f.show(tunProjectA, port)
	c := f.client(0)
	ref, err := tunDial(c, tunProjectA, port)
	if err != nil {
		t.Fatal(err)
	}
	first := tunOpenRef(t, c, ref)
	tunWrite(t, first, "a")
	tunExpect(t, first, "a")
	tunEnds(t, tunOpenRef(t, c, ref), client.ErrChannelReset, "a second use of an id")
	stub := &tunStub{ref: ref}
	f.svc.Tunnel(context.Background(), stub)
	if !stub.reset {
		t.Fatal("the service served a used id again")
	}
	tunWrite(t, first, "b")
	tunExpect(t, first, "b")
}

func TestF25_B_idOfAnotherConnectionRefused(t *testing.T) {
	f := newTunFixture(t)
	port, _ := tunServe(t, "127.0.0.1:0", tunEcho)
	f.show(tunProjectA, port)
	owner, other := f.client(0), f.client(1)
	ref, err := tunDial(owner, tunProjectA, port)
	if err != nil {
		t.Fatal(err)
	}
	tunEnds(t, tunOpenRef(t, other, ref), client.ErrChannelReset, "another device's id")
	ch := tunOpenRef(t, owner, ref)
	tunWrite(t, ch, "mine")
	tunExpect(t, ch, "mine")
}

func TestF25_B_idExpires(t *testing.T) {
	f := newTunFixture(t)
	port, _ := tunServe(t, "127.0.0.1:0", tunEcho)
	f.show(tunProjectA, port)
	c := f.client(0)
	early, err := tunDial(c, tunProjectA, port)
	if err != nil {
		t.Fatal(err)
	}
	late, err := tunDial(c, tunProjectA, port)
	if err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(29 * time.Second)
	ch := tunOpenRef(t, c, early)
	tunWrite(t, ch, "in time")
	tunExpect(t, ch, "in time")
	f.clk.Advance(time.Second)
	tunEnds(t, tunOpenRef(t, c, late), client.ErrChannelReset, "an id after 30 seconds")
}

func TestF25_B_65thTunnelOfADeviceRefused(t *testing.T) {
	f := newTunFixture(t)
	port, _ := tunServe(t, "127.0.0.1:0", tunEcho)
	f.show(tunProjectA, port)
	c := f.client(0)
	var open []*client.Channel
	for range 64 {
		ch := tunOpen(t, c, port)
		tunWrite(t, ch, "x")
		tunExpect(t, ch, "x")
		open = append(open, ch)
	}
	_, err := tunDial(c, tunProjectA, port)
	tunRefused(t, err, "resource_exhausted", "the 65th tunnel")
	if _, err := tunDial(f.client(1), tunProjectA, port); err != nil {
		t.Fatalf("another device: %v", err)
	}
	if err := open[0].Close(); err != nil {
		t.Fatal(err)
	}
	tunEnds(t, open[0], io.EOF, "closed tunnel")
	tunUntil(t, func() bool {
		_, err := tunDial(c, tunProjectA, port)
		return err == nil
	}, "the closed tunnel frees its place")
}

func TestF25_B_serverHoldsAtMost256(t *testing.T) {
	f := newTunFixture(t)
	f.show(tunProjectA, 3000)
	for n := range 4 {
		c := f.client(n)
		for range 64 {
			if _, err := tunDial(c, tunProjectA, 3000); err != nil {
				t.Fatalf("device %d: %v", n, err)
			}
		}
	}
	fifth := f.client(4)
	_, err := tunDial(fifth, tunProjectA, 3000)
	tunRefused(t, err, "resource_exhausted", "the 257th tunnel")
	f.clk.Advance(30 * time.Second) // ids never opened give their places back
	if _, err := tunDial(fifth, tunProjectA, 3000); err != nil {
		t.Fatalf("after the unused ids expired: %v", err)
	}
}

func TestF25_B_connectsToIPv6Loopback(t *testing.T) {
	f := newTunFixture(t)
	port, _ := tunServe(t, "[::1]:0", tunEcho)
	f.show(tunProjectA, port)
	ch := tunOpen(t, f.client(0), port)
	tunWrite(t, ch, "six")
	tunExpect(t, ch, "six")
}

func TestF25_B_halfCloseOfTheApp(t *testing.T) {
	f := newTunFixture(t)
	port, _ := tunServe(t, "127.0.0.1:0", func(c *net.TCPConn) {
		b, err := io.ReadAll(c)
		if err == nil {
			_, _ = fmt.Fprintf(c, "got %s", b)
		}
	})
	f.show(tunProjectA, port)
	ch := tunOpen(t, f.client(0), port)
	tunWrite(t, ch, "question")
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	tunExpect(t, ch, "got question")
	tunEnds(t, ch, io.EOF, "after the answer")
}

func TestF25_B_halfCloseOfThePort(t *testing.T) {
	f := newTunFixture(t)
	got := make(chan string, 1)
	port, _ := tunServe(t, "127.0.0.1:0", func(c *net.TCPConn) {
		_, _ = io.WriteString(c, "hello")
		_ = c.CloseWrite()
		b, _ := io.ReadAll(c)
		got <- string(b)
	})
	f.show(tunProjectA, port)
	ch := tunOpen(t, f.client(0), port)
	tunExpect(t, ch, "hello")
	tunEnds(t, ch, io.EOF, "the port's half-close")
	tunWrite(t, ch, "still sending")
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	if s := tunRecv(t, got, "the port to read"); s != "still sending" {
		t.Fatalf("the port read %q after its half-close", s)
	}
}

func TestF25_B_idleTunnelCloses(t *testing.T) {
	f := newTunFixture(t)
	port, ended := tunServe(t, "127.0.0.1:0", tunEcho)
	f.show(tunProjectA, port)
	ch := tunOpen(t, f.client(0), port)
	tunWrite(t, ch, "a")
	tunExpect(t, ch, "a")
	for _, b := range []string{"b", "c"} { // bytes within the limit keep it open
		f.clk.Advance(9 * time.Minute)
		tunWrite(t, ch, b)
		tunExpect(t, ch, b)
	}
	f.clk.Advance(10 * time.Minute)
	tunEnds(t, ch, client.ErrChannelReset, "after 10 idle minutes")
	tunRecv(t, ended, "the port's connection to end")
}

func (f *tunFixture) tunnels() int {
	f.svc.tunnels.mu.Lock()
	defer f.svc.tunnels.mu.Unlock()
	return len(f.svc.tunnels.entries)
}

func TestF25_B_disconnectEndsTunnelsAndLeavesNoGoroutine(t *testing.T) {
	f := newTunFixture(t)
	port, ended := tunServe(t, "127.0.0.1:0", tunEcho)
	// A port that never reads, so that the copy towards it blocks.
	release := make(chan struct{})
	stuck, _ := tunServe(t, "127.0.0.1:0", func(*net.TCPConn) { <-release })
	t.Cleanup(func() { close(release) })
	f.show(tunProjectA, port)
	f.show(tunProjectA, stuck)
	baseline := runtime.NumGoroutine()

	c := f.client(0)
	for range 3 {
		ch := tunOpen(t, c, port)
		tunWrite(t, ch, "x")
		tunExpect(t, ch, "x")
	}
	tunWrite(t, tunOpen(t, c, stuck), strings.Repeat("s", 4<<20))
	tunUntil(t, func() bool { return f.tunnels() == 4 }, "four tunnels are open")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		tunRecv(t, ended, "the port's connection to end")
	}
	tunRecv(t, f.served, "Serve to return")
	tunUntil(t, func() bool { return f.tunnels() == 0 }, "no tunnel is left")

	deadline := time.Now().Add(tunWait)
	// The stuck port's own goroutines stay until the cleanup: its accept handler.
	for runtime.NumGoroutine() > baseline+1 {
		if time.Now().After(deadline) {
			var b strings.Builder
			_ = pprof.Lookup("goroutine").WriteTo(&b, 1)
			t.Fatalf("%d goroutines, baseline %d:\n%s", runtime.NumGoroutine(), baseline, b.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestF25_B_closeEndsEveryTunnel(t *testing.T) {
	f := newTunFixture(t)
	port, ended := tunServe(t, "127.0.0.1:0", tunEcho)
	f.show(tunProjectA, port)
	c := f.client(0)
	ch := tunOpen(t, c, port)
	tunWrite(t, ch, "x")
	tunExpect(t, ch, "x")
	if err := f.svc.Close(); err != nil {
		t.Fatal(err)
	}
	tunEnds(t, ch, client.ErrChannelReset, "after Close")
	tunRecv(t, ended, "the port's connection to end")
	_, err := tunDial(c, tunProjectA, port)
	tunRefused(t, err, "unavailable", "a dial after Close")
}
