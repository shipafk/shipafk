//go:build perf

// The measurements of docs/performance.md. Every number is taken once: a missed target
// fails the run and says by how much, and nothing is retried or averaged away. Nothing that
// a terminal, a hook or a file carries is printed.
package perf_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/platform"
	_ "github.com/shipafk/shipafk/internal/platform/all" // the providers cmd/daemon registers
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/testkit/linkemu"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/direct"
	"github.com/shipafk/shipafk/internal/transport/relay"
	"github.com/shipafk/shipafk/test/harness"
)

const (
	samples = 200 // repeats of every latency measurement
	warmups = 10  // uncounted repeats before them

	linkRate  = 10_000_000            // bits per second each way, as in test/echo
	linkDelay = 10 * time.Millisecond // one way, as in test/echo
	readChunk = 8 << 10

	fileSize  = 4 << 20 // bytes of one transfer
	transfers = 3       // transfers in each direction
	minShare  = 0.80    // of the slower link

	idleSettle   = 5 * time.Second
	idlePace     = 50 * time.Millisecond // between two of the memory samples
	idleMemLimit = 60 << 20              // bytes
	idleCPULimit = 1.0                   // percent of one core
	sizeLimit    = 40 << 20              // bytes of one daemon binary

	echoEnv  = "PERF_ECHO_CHILD"
	ipHeader = "X-Perf-Client"
	project  = "01J0000000000000000000000P"
)

// TestMain also runs the two child processes: the shell of the echo terminal and the daemon
// whose start and idle footprint are measured.
func TestMain(m *testing.M) {
	if os.Getenv(echoEnv) != "" {
		// Answers every input line with "ok:" and the line. The PTY's own echo of the typed
		// line has no "ok:", so only this answer completes a sample.
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			fmt.Printf("ok:%s\n", sc.Text())
		}
		os.Exit(0)
	}
	testkit.HelperMain(m, map[string]testkit.HelperFunc{"daemon": daemonChild})
}

// daemonChild runs every module of the daemon on the home directory args[0], prints "ready"
// once all started and stops when its input closes. The master key is a file in that
// directory, so that the user's key store is never touched.
func daemonChild(args []string) int {
	if len(args) != 1 {
		return 2
	}
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, args[0])
	platform.RegisterMasterKeyProvider(secret.NewFileProvider(filepath.Join(args[0], "perf.key")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { // ends with the process, which the parent owns
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	mods := append(daemon.Registered(), daemon.Module{Name: "zz-perf-ready", Order: 1 << 30, Init: func(*daemon.Deps) error {
		fmt.Println("ready")
		return nil
	}})
	if err := daemon.Run(ctx, daemon.Options{Layout: l, ForceRoot: true}, mods); err != nil {
		fmt.Fprintln(os.Stderr, "perf daemon:", err)
		return 1
	}
	return 0
}

// ---- the report ----

// The rows the run must produce. A row that was not measured is printed as such and fails
// the run.
const (
	rowRelayEcho  = "terminal echo, relay (emulated link, 10 Mbit/s, 20 ms round trip, not 4G)"
	rowDirectEcho = "terminal echo, direct (TLS on loopback, no network delay)"
	rowHook       = "hook sent to event on a connected device (emulated link)"
	rowApproval   = "approval decision to the hook's answer (emulated link)"
	rowReconnect  = "reconnect after a cut connection, to a terminal echo (emulated link)"
	rowStart      = "daemon start, process start to ready"
	rowMemory     = "daemon idle resident memory"
	rowCPU        = "daemon idle processor use, % of one core"
	rowDownload   = "file download through the relay, Mbit/s"
	rowUpload     = "file upload through the relay, Mbit/s"
)

type row struct{ name, target, median, p95, max, verdict string }

type report struct{ rows []row }

var latencyLimits = map[string]time.Duration{
	rowRelayEcho:  150 * time.Millisecond,
	rowDirectEcho: 60 * time.Millisecond,
	rowHook:       300 * time.Millisecond,
	rowApproval:   time.Second,
	rowReconnect:  3 * time.Second,
}

// rank is the nearest-rank percentile p of sorted s.
func rank[T any](s []T, p int) T { return s[(p*len(s)+99)/100-1] }

// missed says by how much got is above limit; "" when it is within it.
func missed(got, limit time.Duration) string {
	if got <= limit {
		return ""
	}
	return fmt.Sprintf("MISSED by %v (%.0f%% over %v)", round(got-limit), 100*float64(got-limit)/float64(limit), limit)
}

func round(d time.Duration) time.Duration { return d.Round(100 * time.Microsecond) }

// latency adds the row of d and fails t when its p95 is above the row's limit. A row
// without a limit has no verdict.
func (r *report) latency(t *testing.T, name string, d []time.Duration) {
	t.Helper()
	if len(d) < samples {
		t.Fatalf("%s: %d samples, want %d", name, len(d), samples)
	}
	s := slices.Sorted(slices.Values(d))
	out := row{name: name, target: "no target", median: round(rank(s, 50)).String(),
		p95: round(rank(s, 95)).String(), max: round(s[len(s)-1]).String(), verdict: "-"}
	if limit, ok := latencyLimits[name]; ok {
		out.target, out.verdict = "p95 <= "+limit.String(), "ok"
		if m := missed(rank(s, 95), limit); m != "" {
			out.verdict = m
			t.Errorf("%s: p95 %v, %s", name, round(rank(s, 95)), m)
		}
	}
	r.rows = append(r.rows, out)
}

// print writes the table of every expected row and fails t for a missing one.
func (r *report) print(t *testing.T, want []string) {
	t.Helper()
	fmt.Printf("\n| Measure | Target | Median | p95 | Maximum | Result |\n|---|---|---|---|---|---|\n")
	for _, name := range want {
		i := slices.IndexFunc(r.rows, func(x row) bool { return x.name == name })
		if i < 0 {
			fmt.Printf("| %s | - | - | - | - | NOT MEASURED |\n", name)
			t.Errorf("%s was not measured", name)
			continue
		}
		x := r.rows[i]
		fmt.Printf("| %s | %s | %s | %s | %s | %s |\n", x.name, x.target, x.median, x.p95, x.max, x.verdict)
	}
}

func TestPerformance(t *testing.T) {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "-race" && s.Value == "true" {
				t.Fatal("run without -race: the race detector changes every number")
			}
		}
	}
	start := time.Now()
	printMachine()
	r := &report{}
	var want []string
	add := func(names ...string) { want = append(want, names...) }

	add(rowRelayEcho, rowDirectEcho, rowReconnect, rowDownload, rowUpload)
	t.Run("echo, reconnect, transfer", func(t *testing.T) { measureConnections(t, r) })
	add(rowHook, rowApproval)
	t.Run("hook and approval", func(t *testing.T) { measureAgent(t, r) })
	add(rowStart, rowMemory, rowCPU)
	t.Run("daemon start and idle", func(t *testing.T) { measureDaemon(t, r) })
	for _, p := range platforms {
		add(sizeRow(p))
	}
	t.Run("binary size", func(t *testing.T) { measureSizes(t, r) })

	r.print(t, want)
	fmt.Printf("\nrun time %v (meant to stay under 2m0s with a warm build cache)\n", time.Since(start).Round(time.Second))
}

// The verdict itself: a value over its limit is reported with the distance, one at or under
// it is not.
func TestPerformance_aMissedTargetSaysByHowMuch(t *testing.T) {
	if got := missed(150*time.Millisecond, 150*time.Millisecond); got != "" {
		t.Errorf("at the limit: %q", got)
	}
	if got := missed(180*time.Millisecond, 150*time.Millisecond); got != "MISSED by 30ms (20% over 150ms)" {
		t.Errorf("over the limit: %q", got)
	}
	if got := rank([]int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20}, 95); got != 19 {
		t.Errorf("p95 of 1..20 is %d, want 19", got)
	}
}

// ---- machine, system and load ----

// output is the trimmed output of a program, or "unknown".
func output(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, name, args...).Output()
	if s := strings.TrimSpace(string(b)); err == nil && s != "" {
		return s
	}
	return "unknown"
}

// printMachine prints what the numbers were taken on. It names no host and no user.
func printMachine() {
	cpu, system, load := "unknown", "unknown", "unknown"
	switch runtime.GOOS {
	case "darwin":
		cpu = output("sysctl", "-n", "machdep.cpu.brand_string")
		system = "macOS " + output("sw_vers", "-productVersion")
		load = output("sysctl", "-n", "vm.loadavg")
	case "windows":
		cpu = os.Getenv("PROCESSOR_IDENTIFIER")
		system = output("cmd", "/c", "ver")
		load = output("powershell", "-NoProfile", "-Command", "(Get-CimInstance Win32_Processor).LoadPercentage") + " % processor load"
	default:
		if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for line := range strings.SplitSeq(string(b), "\n") {
				if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
					cpu = strings.TrimSpace(v)
					break
				}
			}
		}
		system = output("uname", "-sr")
		if b, err := os.ReadFile("/proc/loadavg"); err == nil {
			load = strings.TrimSpace(string(b))
		}
	}
	fmt.Printf("machine: %s, %d cores, %s/%s\nsystem: %s, %s\nload before the run: %s\n",
		cpu, runtime.NumCPU(), runtime.GOOS, runtime.GOARCH, system, runtime.Version(), load)
}

// ---- rig pieces ----

// shortHome is a temporary home whose Unix socket paths stay short enough.
func shortHome(t *testing.T) string {
	t.Helper()
	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp"
	}
	home, err := os.MkdirTemp(root, "pf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	return home
}

// homeTB makes the harness use a home that the test prepared.
type homeTB struct {
	testing.TB
	dir string
}

func (h homeTB) TempDir() string { return h.dir }

func writeConfig(t *testing.T, home string, cfg map[string]any) {
	t.Helper()
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(l.Config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(l.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func modules(t *testing.T, orders ...int) []daemon.Module {
	t.Helper()
	var out []daemon.Module
	for _, order := range orders {
		i := slices.IndexFunc(daemon.Registered(), func(m daemon.Module) bool { return m.Order == order })
		if i < 0 {
			t.Fatalf("no daemon module registered at order %d", order)
		}
		out = append(out, daemon.Registered()[i])
	}
	return out
}

// startRelay serves the relay on loopback. Each request gets its own client address in a
// trusted header, so that the limit of 20 attempts a minute, which stays as it is, does not
// refuse the repeated reconnects of one measuring machine.
func startRelay(t *testing.T) string {
	t.Helper()
	rs := relay.New(relay.Config{Logger: slog.New(slog.DiscardHandler), Limits: relay.Limits{ClientIPHeader: ipHeader}})
	var n atomic.Uint32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := n.Add(1)
		r.Header.Set(ipHeader, netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}).String())
		rs.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	return "ws" + strings.TrimPrefix(hs.URL, "http")
}

// link splices loopback connections to target through one emulated link per direction.
type link struct {
	url   string
	mu    sync.Mutex
	socks []net.Conn
}

// cut drops every connection that crosses the link now, as a change of network does. New
// connections are accepted at once.
func (l *link) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.socks {
		_ = s.Close()
	}
	l.socks = nil
}

func startLink(t *testing.T, target string) *link {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("link listener: %v", err)
	}
	l := &link{url: "ws://" + ln.Addr().String()}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			near, err := ln.Accept()
			if err != nil {
				return
			}
			far, err := net.Dial("tcp", strings.TrimPrefix(target, "ws://"))
			if err != nil {
				_ = near.Close()
				continue
			}
			l.mu.Lock()
			l.socks = append(l.socks, near, far)
			l.mu.Unlock()
			wg.Go(func() { shape(near, far) })
			wg.Go(func() { shape(far, near) })
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		l.cut()
		wg.Wait()
	})
	return l
}

// shape copies src to dst through one direction of the emulated link until either fails.
func shape(src, dst net.Conn) {
	lk := linkemu.New(linkemu.Config{BitsPerSecond: linkRate, Delay: linkDelay})
	out := make(chan struct{})
	go func() {
		defer close(out)
		for {
			msg, err := lk.Read()
			if err != nil {
				return
			}
			if _, err := dst.Write(msg); err != nil {
				_ = src.Close()
				return
			}
		}
	}()
	buf := make([]byte, readChunk)
	var prev <-chan struct{}
	for {
		n, err := src.Read(buf)
		if n > 0 {
			done := lk.Write(buf[:n])
			if prev != nil {
				<-prev // at most one chunk waits: the sender meets back-pressure
			}
			prev = done
		}
		if err != nil {
			break
		}
	}
	lk.Close()
	_ = dst.Close()
	<-out
}

// dialRelay connects d through the link and the relay. The relay answers "offline" until
// the daemon's control socket is up, so only that case is tried again, and only here,
// before anything is measured.
func dialRelay(t *testing.T, rig *harness.Rig, d *harness.Device, l *link, onConnect func()) *client.Client {
	t.Helper()
	cfg := client.Config{
		URL: l.url + "/v1/client/" + rig.Server.ID(), Dialer: client.RelayDialer{},
		Static: d.Key, ServerStatic: rig.Server.NoisePublic(), ServerID: rig.Server.ID(), DeviceID: d.DeviceID,
		AppVersion: "1.0.0", Logger: slog.New(slog.DiscardHandler),
	}
	if onConnect != nil {
		cfg.OnConnect = func(context.Context, *client.Client) error { onConnect(); return nil }
	}
	deadline := time.Now().Add(harness.Wait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
		c, err := client.Dial(ctx, cfg)
		cancel()
		if err == nil {
			t.Cleanup(func() { _ = c.Close() })
			return c
		}
		if !errors.Is(err, client.ErrServerOffline) || time.Now().After(deadline) {
			t.Fatalf("dial through the relay: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func call(t *testing.T, c *client.Client, method string, params, into any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, nil)
	if err != nil {
		var ce *client.CallError
		if errors.As(err, &ce) {
			t.Fatalf("%s: code %q", method, ce.DataCode)
		}
		t.Fatalf("%s: %v", method, err)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatalf("%s result: %v", method, err)
		}
	}
}

// ---- terminal ----

var marker = []byte("ok:e")

// term is one attached terminal channel and the numbers of the answers that arrived on it.
type term struct {
	ch      *client.Channel
	answers chan answer
}

type answer struct {
	n  int
	at time.Time
}

// attach attaches c to the terminal and reads it until ctx or the connection ends.
func attach(t *testing.T, ctx context.Context, c *client.Client, id string) *term {
	t.Helper()
	call(t, c, "terminal.attach", map[string]any{"terminal_id": id, "cols": 80, "rows": 24, "replay": true}, nil)
	ch, err := c.OpenChannel(ctx, "terminal", id)
	if err != nil {
		t.Fatalf("OpenChannel(terminal): %v", err)
	}
	// Room for every answer a replay can hold, so that the newest is never dropped.
	x := &term{ch: ch, answers: make(chan answer, 4*(samples+warmups))}
	go func() {
		defer close(x.answers)
		var buf []byte
		for {
			p, err := ch.Read(ctx)
			if err != nil {
				return
			}
			at := time.Now()
			buf = append(buf, p...)
			for {
				i := bytes.Index(buf, marker)
				if i < 0 {
					buf = buf[max(0, len(buf)-len(marker)+1):]
					break
				}
				end := i + len(marker) + 6
				if len(buf) < end {
					buf = buf[i:]
					break
				}
				if n, err := strconv.Atoi(string(buf[i+len(marker) : end])); err == nil {
					select {
					case x.answers <- answer{n, at}:
					default:
					}
				}
				buf = buf[end:]
			}
		}
	}()
	return x
}

// probe types sample n and returns the time its answer arrived.
func (x *term) probe(t *testing.T, ctx context.Context, n int) time.Time {
	t.Helper()
	line := fmt.Appendf(nil, "e%06d\n", n)
	if runtime.GOOS == "windows" { // cmd prints "ok:e<n>"; its echo of the typed line has "ok^:"
		line = fmt.Appendf(nil, "echo ok^:e%06d\r", n)
	}
	if err := x.ch.Write(ctx, line); err != nil {
		t.Fatalf("terminal write of sample %d: %v", n, err)
	}
	deadline := time.NewTimer(harness.Wait)
	defer deadline.Stop()
	for {
		select {
		case a, ok := <-x.answers:
			if !ok {
				t.Fatalf("the terminal channel ended while waiting for sample %d", n)
			}
			// A replay holds earlier answers; their numbers are lower.
			if a.n == n {
				return a.at
			}
		case <-deadline.C:
			t.Fatalf("sample %d: no answer within %v", n, harness.Wait)
		}
	}
}

func openTerminal(t *testing.T, c *client.Client) string {
	t.Helper()
	var shell any
	if runtime.GOOS == "windows" {
		shell = "cmd"
	}
	var res struct {
		TerminalID string `json:"terminal_id"`
	}
	call(t, c, "terminal.open", map[string]any{"project_id": project, "root": "main", "shell": shell, "cols": 80, "rows": 24}, &res)
	return res.TerminalID
}

// echoes takes the samples of one connection.
func echoes(t *testing.T, ctx context.Context, x *term) []time.Duration {
	t.Helper()
	out := make([]time.Duration, 0, samples)
	for n := 1; n <= warmups+samples; n++ {
		start := time.Now()
		if d := x.probe(t, ctx, n).Sub(start); n > warmups {
			out = append(out, d)
		}
	}
	return out
}

// ---- echo, reconnect, transfer ----

func measureConnections(t *testing.T, r *report) {
	if runtime.GOOS != "windows" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("SHELL", exe)
		t.Setenv(echoEnv, "1")
	}
	home := shortHome(t)
	relayURL := startRelay(t)
	certFile, keyFile, roots := certificate(t)
	writeConfig(t, home, map[string]any{
		"relay_url": relayURL, "update_check": false, "tls_cert_file": certFile, "tls_key_file": keyFile,
	})
	mods := modules(t, daemon.OrderProject, daemon.OrderFS, daemon.OrderTerminal, daemon.OrderRelay, daemon.OrderDirect)
	mods = append(mods, daemon.Module{Name: "perf-listen", Order: daemon.OrderRelay - 2, Init: func(d *daemon.Deps) error {
		return daemon.Provide(d, direct.ListenAddr("127.0.0.1:0"))
	}})
	rig := harness.Start(homeTB{t, home}, harness.Options{Modules: mods})

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rig.DB.Exec(`INSERT INTO projects(id, slug, name, path, adopted, default_branch, created_at) VALUES (?,'p','P',?,1,'main',1)`,
		project, root); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	owner := rig.PairOwner(t)
	_ = owner.Client.Close()
	lk := startLink(t, relayURL)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	t.Run("relay echo and reconnect", func(t *testing.T) {
		connected := make(chan struct{}, 8)
		c := dialRelay(t, rig, owner, lk, func() {
			select {
			case connected <- struct{}{}:
			default:
			}
		})
		id := openTerminal(t, c)
		x := attach(t, ctx, c, id)
		r.latency(t, rowRelayEcho, echoes(t, ctx, x))

		// The client redials by itself, as an app does; the sample ends when the terminal
		// answers again.
		var took []time.Duration
		n := warmups + samples
		for i := range warmups + samples {
			for len(connected) > 0 {
				<-connected
			}
			start := time.Now()
			lk.cut()
			select {
			case <-connected:
			case <-time.After(harness.Wait):
				t.Fatalf("reconnect %d: no new connection within %v", i, harness.Wait)
			}
			// OnConnect runs just before the client marks the connection ready; calls work.
			x = attach(t, ctx, c, id)
			n++
			if d := x.probe(t, ctx, n).Sub(start); i >= warmups {
				took = append(took, d)
			}
		}
		r.latency(t, rowReconnect, took)
	})

	t.Run("direct echo", func(t *testing.T) {
		srv, ok := daemon.Lookup[*direct.Server](rig.Deps)
		if !ok || srv == nil || srv.Addr() == nil {
			t.Fatal("the direct listener did not start")
		}
		dctx, dcancel := context.WithTimeout(ctx, harness.Wait)
		defer dcancel()
		c, err := client.Dial(dctx, client.Config{
			URL: fmt.Sprintf("wss://%s/v1/client", srv.Addr()), Dialer: tlsDialer{roots},
			Static: owner.Key, ServerStatic: rig.Server.NoisePublic(), ServerID: rig.Server.ID(), DeviceID: owner.DeviceID,
			AppVersion: "1.0.0", Logger: slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatalf("direct dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		r.latency(t, rowDirectEcho, echoes(t, ctx, attach(t, ctx, c, openTerminal(t, c))))
	})

	t.Run("transfer", func(t *testing.T) {
		data := make([]byte, fileSize)
		_, _ = rand.Read(data)
		if err := os.WriteFile(filepath.Join(root, "down.bin"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		c := dialRelay(t, rig, owner, lk, nil)
		var down, up []float64
		for i := range transfers {
			down = append(down, download(t, ctx, c, data))
			up = append(up, upload(t, ctx, c, fmt.Sprintf("up-%d.bin", i), root, data))
		}
		r.throughput(t, rowDownload, down)
		r.throughput(t, rowUpload, up)
	})
}

// throughput adds the row of the rates in Mbit/s and fails t when the slowest is below the
// target. The p95 column holds the rate that 95% of the transfers reached, which with so few
// is the slowest; the maximum is the fastest.
func (r *report) throughput(t *testing.T, name string, rates []float64) {
	t.Helper()
	s := slices.Sorted(slices.Values(rates))
	want := minShare * linkRate / 1e6
	out := row{name: name, target: fmt.Sprintf(">= %.2f", want), median: fmt.Sprintf("%.2f", rank(s, 50)),
		p95: fmt.Sprintf("%.2f", s[0]), max: fmt.Sprintf("%.2f", s[len(s)-1]), verdict: "ok"}
	if s[0] < want {
		out.verdict = fmt.Sprintf("MISSED by %.2f Mbit/s", want-s[0])
		t.Errorf("%s: slowest %.2f, %s (target %.2f)", name, s[0], out.verdict, want)
	}
	r.rows = append(r.rows, out)
}

func mbits(n int, d time.Duration) float64 { return float64(n*8) / d.Seconds() / 1e6 }

func download(t *testing.T, ctx context.Context, c *client.Client, want []byte) float64 {
	t.Helper()
	start := time.Now()
	var begun struct {
		Download string `json:"download"`
	}
	call(t, c, "fs.download.begin", map[string]any{"project_id": project, "root": "main", "path": "down.bin", "offset": 0}, &begun)
	ch, err := c.OpenChannel(ctx, "download", begun.Download)
	if err != nil {
		t.Fatalf("OpenChannel(download): %v", err)
	}
	got := make([]byte, 0, len(want))
	for {
		p, err := ch.Read(ctx)
		got = append(got, p...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("download after %d bytes: %v", len(got), err)
		}
	}
	took := time.Since(start)
	if !bytes.Equal(got, want) {
		t.Fatalf("the download differs from the file (%d of %d bytes)", len(got), len(want))
	}
	return mbits(len(got), took)
}

// upload times a file until the server closed the channel, which it does after the commit.
func upload(t *testing.T, ctx context.Context, c *client.Client, name, root string, data []byte) float64 {
	t.Helper()
	start := time.Now()
	var begun struct {
		Upload string `json:"upload"`
	}
	call(t, c, "fs.upload.begin", map[string]any{"project_id": project, "root": "main", "path": name, "size": len(data), "offset": 0}, &begun)
	ch, err := c.OpenChannel(ctx, "upload", begun.Upload)
	if err != nil {
		t.Fatalf("OpenChannel(upload): %v", err)
	}
	for at := 0; at < len(data); at += 32 << 10 {
		if err := ch.Write(ctx, data[at:min(at+32<<10, len(data))]); err != nil {
			t.Fatalf("upload at byte %d: %v", at, err)
		}
	}
	if err := ch.Close(); err != nil {
		t.Fatalf("upload close: %v", err)
	}
	if _, err := ch.Read(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("the upload ended with %v, want a clean close", err)
	}
	took := time.Since(start)
	if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the uploaded file differs (%d bytes, error %v)", len(got), err)
	}
	return mbits(len(data), took)
}

// certificate writes a self-signed certificate for 127.0.0.1, made for this run.
func certificate(t *testing.T) (certFile, keyFile string, roots *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "perf"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:   time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for file, block := range map[string]*pem.Block{certFile: {Type: "CERTIFICATE", Bytes: der}, keyFile: {Type: "PRIVATE KEY", Bytes: kder}} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	roots = x509.NewCertPool()
	roots.AddCert(cert)
	return certFile, keyFile, roots
}

// tlsDialer dials wss with the run's certificate as the only trusted root.
type tlsDialer struct{ roots *x509.CertPool }

func (d tlsDialer) Dial(ctx context.Context, url string) (*conn.Socket, conn.Link, error) {
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: d.roots, MinVersion: tls.VersionTLS12}}}
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		return nil, 0, err
	}
	return conn.NewSocket(ws), conn.LinkDirect, nil
}

// ---- hook and approval ----

// agentStub writes a stand-in for the agent's program: a version, a signed-in status, and
// otherwise a process that leaves its hook token in tokenFile and reads until stopped.
func agentStub(t *testing.T, dir, name, tokenFile string) {
	t.Helper()
	variable, part := brand.EnvPrefix+"HOOK_TOKEN", tokenFile+".part"
	file, body := name, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"--version) echo 99.0.0 ;;\n"+
		"auth) echo '{\"email\":\"owner@example.com\"}' ;;\n"+
		"*) printf %s \"$"+variable+"\" > '"+part+"' && mv '"+part+"' '"+tokenFile+"'; exec cat >/dev/null ;;\n"+
		"esac\n"
	if runtime.GOOS == "windows" {
		file, body = name+".cmd", "@echo off\r\n"+
			"if \"%1\"==\"--version\" (echo 99.0.0& exit /b 0)\r\n"+
			"if \"%1\"==\"auth\" (echo {\"email\":\"owner@example.com\"}& exit /b 0)\r\n"+
			">\""+part+"\" echo %"+variable+"%\r\n"+
			"move /y \""+part+"\" \""+tokenFile+"\" >nul\r\n"+
			":read\r\n"+
			"set /p line=\r\n"+
			"goto read\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

type hookReply struct {
	allowed bool
	at      time.Time
	err     error
}

// sendHook sends one event to the hook endpoint as the hook command does.
func sendHook(endpoint, token, sessionID string, event map[string]any) hookReply {
	local, err := platform.CurrentLocal()
	if err != nil {
		return hookReply{err: err}
	}
	line, err := json.Marshal(map[string]any{"token": token, "session_id": sessionID, "event": event})
	if err != nil {
		return hookReply{err: err}
	}
	c, err := local.Dial(endpoint)
	if err != nil {
		return hookReply{err: err}
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(harness.Wait)); err != nil {
		return hookReply{err: err}
	}
	if _, err := c.Write(append(line, '\n')); err != nil {
		return hookReply{err: err}
	}
	out, err := bufio.NewReader(c).ReadString('\n')
	return hookReply{allowed: strings.Contains(out, `"behavior":"allow"`), at: time.Now(), err: err}
}

type eventPayload struct {
	ToolUseID  string `json:"tool_use_id"`
	ApprovalID string `json:"approval_id"`
}

// waitEvent reads the device's notifications until a session event of kind arrives that ok
// accepts, and returns its payload.
func waitEvent(t *testing.T, c *client.Client, kind string, ok func(eventPayload) bool) eventPayload {
	t.Helper()
	deadline := time.NewTimer(harness.Wait)
	defer deadline.Stop()
	for {
		select {
		case n, open := <-c.Notifications():
			if !open {
				t.Fatalf("the connection ended while waiting for a %s event", kind)
			}
			var e struct {
				Kind    string       `json:"kind"`
				Payload eventPayload `json:"payload"`
			}
			if n.Method == "session.event" && json.Unmarshal(n.Params, &e) == nil && e.Kind == kind && ok(e.Payload) {
				return e.Payload
			}
		case <-deadline.C:
			t.Fatalf("no %s event within %v", kind, harness.Wait)
		}
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	pre := []string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}
	cmd := exec.Command("git", append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func measureAgent(t *testing.T, r *report) {
	var program string
	for _, m := range integration.Load(integrations.FS, "", nil) {
		if m.Category == "agent" && len(m.Detect.Command) > 0 {
			program = m.Detect.Command[0]
			break
		}
	}
	if program == "" {
		t.Fatal("no bundled manifest of an agent")
	}
	stubs := harness.NewStubs(t)
	stubs.Install()
	tokenFile := filepath.Join(t.TempDir(), "token")
	agentStub(t, stubs.Dir, program, tokenFile)

	home := shortHome(t)
	relayURL := startRelay(t)
	writeConfig(t, home, map[string]any{
		"relay_url": relayURL, "update_check": false, "features": []feature.Key{feature.Agent, feature.Sessions},
	})
	rig := harness.Start(homeTB{t, home}, harness.Options{Modules: modules(t, daemon.OrderTerminal, daemon.OrderAgent,
		daemon.OrderHook, daemon.OrderSession, daemon.OrderApproval, daemon.OrderRelay)})
	owner := rig.PairOwner(t)
	_ = owner.Client.Close()
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "commit", "--allow-empty", "-m", "first")
	if _, err := rig.DB.Exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?,'p','P',?,'main',1)`,
		project, dir); err != nil {
		t.Fatal(err)
	}
	c := dialRelay(t, rig, owner, startLink(t, relayURL), nil)

	var started struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
	}
	// The start may wait for the agent's first signal, so it gets longer than other calls.
	sctx, scancel := context.WithTimeout(context.Background(), 3*harness.Wait)
	defer scancel()
	raw, err := c.Call(sctx, "session.start", map[string]any{"project_id": project, "name": "perf", "isolated": true,
		"base_branch": "main", "permission_mode": nil, "model": nil, "prompt": nil}, nil)
	if err != nil {
		t.Fatalf("session.start: %v", err)
	}
	if err := json.Unmarshal(raw, &started); err != nil {
		t.Fatalf("session.start result: %v", err)
	}
	id := started.Session.ID
	var token string
	for deadline := time.Now().Add(30 * time.Second); token == ""; time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(tokenFile); err == nil {
			token = strings.TrimSpace(string(b))
		}
		if token == "" && time.Now().After(deadline) {
			t.Fatal("the agent stand-in did not start")
		}
	}
	rig.Secrets.Add(t, "hook token", token)
	endpoint := rig.Layout.Hook
	if got := sendHook(endpoint, token, id, map[string]any{"hook_event_name": "SessionStart", "source": "startup"}); got.err != nil {
		t.Fatal(got.err)
	}

	var seen []time.Duration
	for i := range warmups + samples {
		use := fmt.Sprintf("t%d", i)
		done := make(chan hookReply, 1)
		start := time.Now()
		go func() {
			done <- sendHook(endpoint, token, id, map[string]any{"hook_event_name": "PreToolUse",
				"tool_use_id": use, "tool_name": "Bash", "tool_input": map[string]any{"command": "true"}})
		}()
		waitEvent(t, c, "tool_started", func(p eventPayload) bool { return p.ToolUseID == use })
		d := time.Since(start)
		if got := <-done; got.err != nil {
			t.Fatal(got.err)
		}
		if i >= warmups {
			seen = append(seen, d)
		}
	}
	r.latency(t, rowHook, seen)

	var decided []time.Duration
	for i := range warmups + samples {
		done := make(chan hookReply, 1)
		go func() {
			done <- sendHook(endpoint, token, id, map[string]any{"hook_event_name": "PermissionRequest",
				"tool_name": "Bash", "tool_input": map[string]any{"command": "true"}})
		}()
		asked := waitEvent(t, c, "approval_requested", func(p eventPayload) bool { return p.ApprovalID != "" })
		start := time.Now()
		call(t, c, "approval.decide", map[string]any{"approval_id": asked.ApprovalID, "decision": "allow"}, nil)
		got := <-done
		if got.err != nil || !got.allowed {
			t.Fatalf("approval %d: the hook was not told to allow (error %v)", i, got.err)
		}
		if i >= warmups {
			decided = append(decided, got.at.Sub(start))
		}
	}
	r.latency(t, rowApproval, decided)
}

// ---- daemon start and idle footprint ----

// startDaemon runs the daemon child and returns once it is ready, with the time that took.
// stop closes its input and waits for it.
func startDaemon(t *testing.T, home string) (pid int, took time.Duration, stop func()) {
	t.Helper()
	cmd := testkit.HelperCommand(t, "daemon", home)
	cmd.Env = append(cmd.Env, "HOME="+home, "USERPROFILE="+home)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the daemon: %v", err)
	}
	guard := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
	line, err := bufio.NewReader(out).ReadString('\n')
	took = time.Since(start)
	guard.Stop()
	if err != nil || strings.TrimSpace(line) != "ready" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("the daemon did not become ready: %v: %s", err, stderr.String())
	}
	return cmd.Process.Pid, took, func() {
		_ = in.Close()
		guard := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
		defer guard.Stop()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("the daemon did not stop cleanly: %v: %s", err, stderr.String())
		}
	}
}

func measureDaemon(t *testing.T, r *report) {
	home := shortHome(t)
	var all []string
	for _, k := range feature.Known() {
		all = append(all, string(k))
	}
	// Every switch on, as a new install has them; a relay on loopback; no update check.
	writeConfig(t, home, map[string]any{
		"relay_url": startRelay(t), "update_check": false, "features": all,
		"workspace_root": filepath.Join(home, "workspaces"),
	})

	t.Run("start", func(t *testing.T) {
		var took []time.Duration
		for i := range 1 + samples { // the first start creates the database
			_, d, stop := startDaemon(t, home)
			stop()
			if i > 0 {
				took = append(took, d)
			}
		}
		r.latency(t, rowStart, took)
	})

	t.Run("idle", func(t *testing.T) {
		pid, _, stop := startDaemon(t, home)
		defer stop()
		time.Sleep(idleSettle)
		rss, cpu, window := usage(t, pid)
		if len(rss) < samples || window <= 0 {
			t.Fatalf("%d memory samples over %v, want %d", len(rss), window, samples)
		}
		s := slices.Sorted(slices.Values(rss))
		mib := func(n uint64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }
		if s[0] == 0 {
			t.Fatal("memory could not be read")
		}
		mem := row{name: rowMemory, target: "<= " + mib(idleMemLimit), median: mib(rank(s, 50)),
			p95: mib(rank(s, 95)), max: mib(s[len(s)-1]), verdict: "ok"}
		if top := s[len(s)-1]; top > idleMemLimit {
			mem.verdict = "MISSED by " + mib(top-idleMemLimit)
			t.Errorf("%s: maximum %s, %s", rowMemory, mib(top), mem.verdict)
		}
		percent := 100 * cpu.Seconds() / window.Seconds()
		use := row{name: rowCPU, target: fmt.Sprintf("<= %.0f%%", idleCPULimit),
			median: fmt.Sprintf("%.2f%% (average of %v)", percent, window.Round(time.Second)), p95: "-", max: "-", verdict: "ok"}
		if percent > idleCPULimit {
			use.verdict = fmt.Sprintf("MISSED by %.2f points", percent-idleCPULimit)
			t.Errorf("%s: %.2f%%, %s", rowCPU, percent, use.verdict)
		}
		r.rows = append(r.rows, mem, use)
	})
}

// usage samples the resident memory of pid and returns the processor time it used over the
// sampled window. Linux is read from /proc, macOS through ps, Windows through PowerShell.
func usage(t *testing.T, pid int) (rss []uint64, cpu, window time.Duration) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return windowsUsage(t, pid)
	}
	read := func() (uint64, time.Duration) {
		if runtime.GOOS == "linux" {
			status, err1 := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
			stat, err2 := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if err1 != nil || err2 != nil {
				t.Fatalf("read /proc: %v", errors.Join(err1, err2))
			}
			var kib uint64
			for line := range strings.SplitSeq(string(status), "\n") {
				if f := strings.Fields(line); len(f) > 1 && f[0] == "VmRSS:" {
					kib, _ = strconv.ParseUint(f[1], 10, 64)
				}
			}
			// The fields after the name; utime and stime are the 12th and 13th, in ticks of 10 ms.
			f := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
			if len(f) < 13 {
				t.Fatal("unreadable /proc stat")
			}
			user, err1 := strconv.Atoi(f[11])
			system, err2 := strconv.Atoi(f[12])
			if err1 != nil || err2 != nil {
				t.Fatal("unreadable processor time in /proc stat")
			}
			return kib << 10, time.Duration(user+system) * 10 * time.Millisecond
		}
		f := strings.Fields(output("ps", "-o", "rss=,time=", "-p", strconv.Itoa(pid)))
		if len(f) != 2 {
			t.Fatal("ps did not report the daemon")
		}
		kib, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			t.Fatalf("ps memory: %v", err)
		}
		used, err := cpuTime(f[1])
		if err != nil {
			t.Fatalf("ps processor time: %v", err)
		}
		return kib << 10, used
	}
	start := time.Now()
	_, before := read()
	var after time.Duration
	for range samples {
		time.Sleep(idlePace)
		var b uint64
		b, after = read()
		rss = append(rss, b)
	}
	return rss, after - before, time.Since(start)
}

// cpuTime reads the time column of ps: [[dd-]hh:]mm:ss[.cc].
func cpuTime(s string) (time.Duration, error) {
	var days float64
	if d, rest, ok := strings.Cut(s, "-"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return 0, err
		}
		days, s = float64(n), rest
	}
	var total float64
	for part := range strings.SplitSeq(s, ":") {
		v, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, err
		}
		total = total*60 + v
	}
	return time.Duration((days*24*3600 + total) * float64(time.Second)), nil
}

func TestPerformance_processorTimeOfPsIsRead(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"0:00.25":    250 * time.Millisecond,
		"2:03.50":    123500 * time.Millisecond,
		"01:00:01":   time.Hour + time.Second,
		"1-00:00:00": 24 * time.Hour,
	} {
		if got, err := cpuTime(in); err != nil || got != want {
			t.Errorf("cpuTime(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
	if _, err := cpuTime("soon"); err == nil {
		t.Error("cpuTime accepts a word")
	}
}

// windowsUsage takes all samples in one PowerShell, whose start takes too long to repeat.
func windowsUsage(t *testing.T, pid int) (rss []uint64, cpu, window time.Duration) {
	t.Helper()
	script := fmt.Sprintf("$p = Get-Process -Id %d; $w = [Diagnostics.Stopwatch]::StartNew(); $a = $p.TotalProcessorTime.TotalMilliseconds; "+
		"1..%d | ForEach-Object { Start-Sleep -Milliseconds %d; $p.Refresh(); $p.WorkingSet64 }; "+
		"'cpu ' + [long]($p.TotalProcessorTime.TotalMilliseconds - $a); 'window ' + $w.ElapsedMilliseconds",
		pid, samples, idlePace.Milliseconds())
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command", script).Output()
	if err != nil {
		t.Fatalf("powershell: %v", err)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseUint(f[len(f)-1], 10, 64)
		if err != nil {
			t.Fatalf("powershell output: %v", err)
		}
		switch f[0] {
		case "cpu":
			cpu = time.Duration(n) * time.Millisecond
		case "window":
			window = time.Duration(n) * time.Millisecond
		default:
			rss = append(rss, n)
		}
	}
	return rss, cpu, window
}

// ---- binary size ----

var platforms = []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64", "windows/arm64"}

func sizeRow(p string) string { return "daemon binary size, " + p }

// measureSizes builds the daemon for every platform without cgo and with -trimpath only:
// symbols stay in, so a release build that drops them is not larger.
func measureSizes(t *testing.T, r *report) {
	dir := t.TempDir()
	for _, p := range platforms {
		goos, goarch, _ := strings.Cut(p, "/")
		bin := filepath.Join(dir, goos+"-"+goarch)
		cmd := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", bin, "../../cmd/daemon")
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("build %s: %v\n%s", p, err, out)
			continue
		}
		fi, err := os.Stat(bin)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		size := fmt.Sprintf("%.1f MiB", float64(fi.Size())/(1<<20))
		out := row{name: sizeRow(p), target: "<= 40 MiB", median: size, p95: "-", max: "-", verdict: "ok"}
		if fi.Size() > sizeLimit {
			out.verdict = fmt.Sprintf("MISSED by %.1f MiB", float64(fi.Size()-sizeLimit)/(1<<20))
			t.Errorf("%s: %s, %s", out.name, size, out.verdict)
		}
		r.rows = append(r.rows, out)
	}
}
