package ctl_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/testkit"
)

// S29: the ctl module (wire_ctl.go, OrderCtl) is started through daemon.Run in a temp dir
// with a layout from platform.Paths (never the real run directory). Modules register
// commands with daemon.HandleCtl from Init, before or after the ctl module; the CLI side
// is ctl.Call and ctl.Dial. The wire format is in the package doc of internal/ctl.

const wait = 5 * time.Second

func ctlModule(t *testing.T) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderCtl {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at OrderCtl, want exactly 1 (the ctl module of wire_ctl.go)", len(found))
	}
	return found[0]
}

// tempBase is a fresh short directory: macOS holds only 103 bytes of socket path, which
// the default per-user temp directory plus a test name can exceed.
func tempBase(t *testing.T) string {
	t.Helper()
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = ""
	}
	base, err := os.MkdirTemp(root, "ctl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	return base
}

var userSeq atomic.Int64

// layoutAt is the layout of this OS for home; on Windows the user name, and so the pipe
// name, is unique to the test.
func layoutAt(home string) platform.Layout {
	env := map[string]string{
		"LOCALAPPDATA": filepath.Join(home, "AppData"),
		"USERNAME":     fmt.Sprintf("ctltest%d-%d", os.Getpid(), userSeq.Add(1)),
	}
	return platform.Paths(runtime.GOOS, func(k string) string { return env[k] }, home)
}

type daemonRun struct {
	cancel  context.CancelFunc
	done    chan error
	stopped bool
}

// start runs the ctl module plus extra; it returns once every Init ran, or Run's error.
func start(t *testing.T, l platform.Layout, extra ...daemon.Module) (*daemonRun, error) {
	t.Helper()
	ready := make(chan struct{})
	mods := append([]daemon.Module{
		ctlModule(t),
		{Name: "test-ready", Order: daemon.OrderDirect + 1000, Init: func(*daemon.Deps) error { close(ready); return nil }},
	}, extra...)
	ctx, cancel := context.WithCancel(context.Background())
	r := &daemonRun{cancel: cancel, done: make(chan error, 1)}
	go func() {
		r.done <- daemon.Run(ctx, daemon.Options{Layout: l, Geteuid: func() int { return 1000 }}, mods)
	}()
	select {
	case <-ready:
		t.Cleanup(func() { r.stop(t) })
		return r, nil
	case err := <-r.done:
		cancel()
		if err == nil {
			err = errors.New("daemon.Run returned nil before every module started")
		}
		return nil, err
	case <-time.After(wait):
		cancel()
		t.Fatalf("daemon did not start within %v", wait)
		return nil, nil
	}
}

func mustStart(t *testing.T, l platform.Layout, extra ...daemon.Module) *daemonRun {
	t.Helper()
	r, err := start(t, l, extra...)
	if err != nil {
		t.Fatalf("daemon.Run: %v", err)
	}
	return r
}

func (r *daemonRun) stop(t *testing.T) {
	t.Helper()
	if r.stopped {
		return
	}
	r.stopped = true
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			t.Errorf("daemon stop: %v", err)
		}
	case <-time.After(wait):
		t.Fatalf("daemon did not stop within %v", wait)
	}
}

func handlers(name string, order int, hs map[string]ctl.Handler) daemon.Module {
	return daemon.Module{Name: name, Order: order, Init: func(d *daemon.Deps) error {
		for n, fn := range hs {
			if err := daemon.HandleCtl(d, n, fn); err != nil {
				return err
			}
		}
		return nil
	}}
}

func value(v any) ctl.Handler {
	return func(context.Context, json.RawMessage) (any, error) { return v, nil }
}

func echo(_ context.Context, p json.RawMessage) (any, error) { return p, nil }

func call(ep, method string, params, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return ctl.Call(ctx, ep, method, params, out)
}

func dialRaw(t *testing.T, ep string) net.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, err := ctl.Dial(ctx, ep)
	if err != nil {
		t.Fatalf("ctl.Dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(wait))
	return c
}

type wireResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *ctl.Error      `json:"error"`
}

func readResponse(t *testing.T, c net.Conn) wireResponse {
	t.Helper()
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		t.Fatalf("reading the response line: %v (got %d bytes)", err, len(line))
	}
	var r wireResponse
	if err := json.Unmarshal(line, &r); err != nil {
		t.Fatalf("response is not one JSON object: %v", err)
	}
	return r
}

// sendRaw writes b from a goroutine (the server may stop reading and close) and returns
// the response line.
func sendRaw(t *testing.T, c net.Conn, b []byte) wireResponse {
	t.Helper()
	go c.Write(b)
	return readResponse(t, c)
}

func wantCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	var ce *ctl.Error
	if !errors.As(err, &ce) || ce.Code != code {
		t.Errorf("%s: error %v, want a *ctl.Error with code %q", what, err, code)
	}
}

func TestF05_A1_ctlRoundTripStatusOverSocket(t *testing.T) {
	l := layoutAt(tempBase(t))
	if err := call(l.Ctl, "status", nil, nil); !errors.Is(err, ctl.ErrNotRunning) {
		t.Fatalf("Call with no daemon = %v, want ctl.ErrNotRunning", err)
	}

	type status struct {
		Running bool   `json:"running"`
		Version string `json:"version"`
	}
	want := status{Running: true, Version: "v-test"}
	early := handlers("test-status", daemon.OrderStatus, map[string]ctl.Handler{"status": value(want)})
	late := handlers("test-pair", daemon.OrderPair, map[string]ctl.Handler{
		"echo": echo,
		"refuse": func(context.Context, json.RawMessage) (any, error) {
			return nil, &ctl.Error{Code: "busy", Message: "try later"}
		},
	})
	r := mustStart(t, l, early, late)

	for i := range 3 {
		var got status
		if err := call(l.Ctl, "status", nil, &got); err != nil || got != want {
			t.Fatalf("status call %d = %+v, %v; want %+v", i, got, err, want)
		}
	}
	var got map[string]any
	if err := call(l.Ctl, "echo", map[string]any{"n": 7}, &got); err != nil || got["n"] != 7.0 {
		t.Errorf("echo from a module started after ctl = %v, %v; want n=7", got, err)
	}
	err := call(l.Ctl, "refuse", nil, nil)
	var ce *ctl.Error
	if !errors.As(err, &ce) || *ce != (ctl.Error{Code: "busy", Message: "try later"}) {
		t.Errorf("handler *ctl.Error = %v, want code busy, message %q", err, "try later")
	}

	r.stop(t)
	if err := call(l.Ctl, "status", nil, nil); !errors.Is(err, ctl.ErrNotRunning) {
		t.Errorf("Call after the daemon stopped = %v, want ctl.ErrNotRunning", err)
	}
}

func TestF05_A1_handleCtlRejectsDuplicateAndInvalid(t *testing.T) {
	l := layoutAt(tempBase(t))
	errs := map[string]error{}
	var mu sync.Mutex
	record := func(k string, err error) {
		mu.Lock()
		errs[k] = err
		mu.Unlock()
	}
	ok := value("ok")
	early := daemon.Module{Name: "test-early", Order: daemon.OrderStatus, Init: func(d *daemon.Deps) error {
		record("first", daemon.HandleCtl(d, "dup", ok))
		record("duplicate", daemon.HandleCtl(d, "dup", ok))
		record("empty name", daemon.HandleCtl(d, "", ok))
		record("nil handler", daemon.HandleCtl(d, "nil", nil))
		return nil
	}}
	late := daemon.Module{Name: "test-late", Order: daemon.OrderUpdate, Init: func(d *daemon.Deps) error {
		record("duplicate after ctl", daemon.HandleCtl(d, "dup", ok))
		return nil
	}}
	mustStart(t, l, early, late)

	if errs["first"] != nil {
		t.Errorf("first HandleCtl: %v", errs["first"])
	}
	for _, k := range []string{"duplicate", "empty name", "nil handler", "duplicate after ctl"} {
		if errs[k] == nil {
			t.Errorf("HandleCtl accepted a %s", k)
		}
	}
	var s string
	if err := call(l.Ctl, "dup", nil, &s); err != nil || s != "ok" {
		t.Errorf("dup = %q, %v; want the first handler's ok", s, err)
	}
}

func TestF05_A1_unknownMethodError(t *testing.T) {
	l := layoutAt(tempBase(t))
	mustStart(t, l, handlers("test-status", daemon.OrderStatus, map[string]ctl.Handler{"status": value("ok")}))

	wantCode(t, "Call of an unknown method", call(l.Ctl, "no.such.method", map[string]int{"a": 1}, nil), ctl.CodeUnknownMethod)

	r := sendRaw(t, dialRaw(t, l.Ctl), []byte(`{"method":"no.such.method","params":{}}`+"\n"))
	if r.Error == nil || r.Error.Code != ctl.CodeUnknownMethod || len(r.Result) != 0 {
		t.Errorf("raw unknown method = %+v, want only error code %q", r, ctl.CodeUnknownMethod)
	}
	for _, bad := range []string{`{"method":`, `not json`, `["status"]`} {
		r := sendRaw(t, dialRaw(t, l.Ctl), []byte(bad+"\n"))
		if r.Error == nil || r.Error.Code != ctl.CodeInvalidRequest {
			t.Errorf("request %q = %+v, want error code %q", bad, r, ctl.CodeInvalidRequest)
		}
	}
	var s string
	if err := call(l.Ctl, "status", nil, &s); err != nil || s != "ok" {
		t.Errorf("status after bad requests = %q, %v; want ok", s, err)
	}
}

// requestOfSize is an echo request line of exactly n bytes, newline excluded.
func requestOfSize(t *testing.T, n int) []byte {
	t.Helper()
	const head, tail = `{"method":"echo","params":"`, `"}`
	pad := n - len(head) - len(tail)
	if pad < 0 {
		t.Fatalf("MaxRequestBytes %d is too small for a request", n)
	}
	return []byte(head + strings.Repeat("x", pad) + tail + "\n")
}

func TestF05_A1_requestSizeCap(t *testing.T) {
	l := layoutAt(tempBase(t))
	mustStart(t, l, handlers("test-echo", daemon.OrderStatus, map[string]ctl.Handler{"echo": echo, "status": value("ok")}))
	limit := ctl.MaxRequestBytes

	r := sendRaw(t, dialRaw(t, l.Ctl), requestOfSize(t, limit))
	if r.Error != nil || len(r.Result) != limit-len(`{"method":"echo","params":}`) {
		t.Errorf("request of exactly MaxRequestBytes: error %v, result of %d bytes; want it answered", r.Error, len(r.Result))
	}

	r = sendRaw(t, dialRaw(t, l.Ctl), requestOfSize(t, limit+1))
	if r.Error == nil || r.Error.Code != ctl.CodeRequestTooLarge {
		t.Errorf("request of MaxRequestBytes+1 = error %v, want code %q", r.Error, ctl.CodeRequestTooLarge)
	}

	// A line that never ends must be refused once it passes the cap, not buffered.
	r = sendRaw(t, dialRaw(t, l.Ctl), []byte(strings.Repeat("y", 4*limit)))
	if r.Error == nil || r.Error.Code != ctl.CodeRequestTooLarge {
		t.Errorf("endless line = error %v, want code %q", r.Error, ctl.CodeRequestTooLarge)
	}

	var s string
	if err := call(l.Ctl, "status", nil, &s); err != nil || s != "ok" {
		t.Errorf("status after oversized requests = %q, %v; want ok", s, err)
	}
}

func TestF05_A1_concurrentClientsDoNotBlockEachOther(t *testing.T) {
	l := layoutAt(tempBase(t))
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	entered := make(chan struct{}, 8)
	block := func(ctx context.Context, _ json.RawMessage) (any, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "released", nil
	}
	r := mustStart(t, l, handlers("test-block", daemon.OrderStatus, map[string]ctl.Handler{"block": block, "status": value("ok")}))
	t.Cleanup(unblock)

	dialRaw(t, l.Ctl) // a client that connects and never writes
	partial := dialRaw(t, l.Ctl)
	if _, err := partial.Write([]byte(`{"method":"sta`)); err != nil { // never finishes its line
		t.Fatal(err)
	}
	blocked := make(chan error, 1)
	go func() {
		var s string
		err := call(l.Ctl, "block", nil, &s)
		if err == nil && s != "released" {
			err = fmt.Errorf("block result %q", s)
		}
		blocked <- err
	}()
	select {
	case <-entered:
	case <-time.After(wait):
		t.Fatal("the block handler was never called")
	}

	const n = 16
	errs := make(chan error, n)
	for range n {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var s string
			err := ctl.Call(ctx, l.Ctl, "status", nil, &s)
			if err == nil && s != "ok" {
				err = fmt.Errorf("status result %q", s)
			}
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Errorf("status beside an idle, a half-written and a blocked client: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := ctl.Call(ctx, l.Ctl, "block", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Call to a stuck handler past the caller's deadline = %v, want context.DeadlineExceeded", err)
	}

	unblock()
	select {
	case err := <-blocked:
		if err != nil {
			t.Errorf("blocked call after release: %v", err)
		}
	case <-time.After(wait):
		t.Error("blocked call did not return after release")
	}
	r.stop(t) // the idle and half-written connections are still open: stop must not wait on them
}

func TestF05_A1_requestBodiesNeverLogged(t *testing.T) {
	l := layoutAt(tempBase(t))
	s := testkit.NewSecrets()
	secret := s.New(t, "ctl request param")
	r := mustStart(t, l, handlers("test-log", daemon.OrderStatus, map[string]ctl.Handler{
		"echo": echo,
		"fail": func(context.Context, json.RawMessage) (any, error) { return nil, errors.New("refused by the test") },
	}))
	params := map[string]string{"token": secret}

	if err := call(l.Ctl, "echo", params, nil); err != nil {
		t.Errorf("echo: %v", err)
	}
	if err := call(l.Ctl, "fail", params, nil); err == nil {
		t.Error("fail handler: no error reached the caller")
	}
	wantCode(t, "unknown method", call(l.Ctl, "no.such.method", params, nil), ctl.CodeUnknownMethod)
	sendRaw(t, dialRaw(t, l.Ctl), []byte(`{"method":"echo","params":{"token":"`+secret+`"`+"\n"))
	sendRaw(t, dialRaw(t, l.Ctl), []byte(`{"method":"echo","params":"`+secret+strings.Repeat("z", ctl.MaxRequestBytes)+`"}`+"\n"))
	r.stop(t)

	entries, err := os.ReadDir(l.Logs)
	if err != nil || len(entries) == 0 {
		t.Fatalf("log directory %s: %v, %d files; want the daemon log", l.Logs, err, len(entries))
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(l.Logs, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		s.AssertAbsent(t, "daemon log "+e.Name(), data)
	}
}
