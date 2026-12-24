package hook_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/hook"
	"github.com/shipafk/shipafk/internal/platform"
	_ "github.com/shipafk/shipafk/internal/platform/all"
)

const wait = 10 * time.Second

const (
	permission = `{"hook_event_name":"PermissionRequest","detail":"private-marker"}`
	other      = `{"hook_event_name":"Stop","detail":"private-marker"}`
)

type handlerFunc func(ctx context.Context, sessionID string, ev agent.HookEvent) ([]byte, error)

func (f handlerFunc) Hook(ctx context.Context, sessionID string, ev agent.HookEvent) ([]byte, error) {
	return f(ctx, sessionID, ev)
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

var userSeq atomic.Int64

// layoutAt is the layout of this OS in a fresh short directory (macOS holds only 103 bytes
// of socket path); on Windows the user name, and so the pipe name, is unique to the test.
func layoutAt(t *testing.T) platform.Layout {
	t.Helper()
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = ""
	}
	base, err := os.MkdirTemp(root, "hk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	env := map[string]string{
		"LOCALAPPDATA": filepath.Join(base, "AppData"),
		"USERNAME":     fmt.Sprintf("hooktest%d-%d", os.Getpid(), userSeq.Add(1)),
	}
	return platform.Paths(runtime.GOOS, func(k string) string { return env[k] }, base)
}

// newServer starts a server with h as its handler; h may be nil.
func newServer(t *testing.T, clk clock.Clock, h hook.Handler) (*hook.Server, platform.Layout, *logBuffer) {
	t.Helper()
	l := layoutAt(t)
	logs := &logBuffer{}
	s := hook.New(hook.Config{Layout: l, Logger: slog.New(slog.NewTextHandler(logs, nil)), Clock: clk})
	if h != nil {
		s.SetHandler(h)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, l, logs
}

func issue(t *testing.T, s *hook.Server, sessionID string) string {
	t.Helper()
	token, err := s.Issue(sessionID)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	return token
}

func dial(t *testing.T, l platform.Layout) net.Conn {
	t.Helper()
	loc, err := platform.CurrentLocal()
	if err != nil {
		t.Fatal(err)
	}
	c, err := loc.Dial(l.Hook)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(wait))
	return c
}

func requestLine(token, sessionID, event string) string {
	return fmt.Sprintf(`{"token":%q,"session_id":%q,"event":%s}`+"\n", token, sessionID, event)
}

// send opens a connection and writes data.
func send(t *testing.T, l platform.Layout, data string) net.Conn {
	t.Helper()
	c := dial(t, l)
	if _, err := c.Write([]byte(data)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	return c
}

func readReply(t *testing.T, c net.Conn) string {
	t.Helper()
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		t.Fatalf("no reply: %v", err)
	}
	return line
}

func call(t *testing.T, l platform.Layout, data string) string {
	t.Helper()
	c := send(t, l, data)
	defer c.Close()
	return readReply(t, c)
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(wait):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

type seen struct {
	ctx     context.Context
	session string
	ev      agent.HookEvent
}

// blocking is a handler that reports each call and answers it once release is closed, or
// gives up when its context ends.
func blocking(entered chan<- seen, release <-chan struct{}) handlerFunc {
	return func(ctx context.Context, id string, ev agent.HookEvent) ([]byte, error) {
		entered <- seen{ctx, id, ev}
		select {
		case <-release:
			return []byte(`{"done":true}`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func TestOnlyTheRightTokenReachesTheHandler(t *testing.T) {
	calls := make(chan seen, 16)
	s, l, logs := newServer(t, nil, handlerFunc(func(ctx context.Context, id string, ev agent.HookEvent) ([]byte, error) {
		calls <- seen{ctx, id, ev}
		return []byte("{\n  \"ok\": true\n}"), nil
	}))
	one, two, gone := issue(t, s, "s1"), issue(t, s, "s2"), issue(t, s, "s3")
	s.Forget("s3")

	if b, err := base64.RawURLEncoding.DecodeString(one); err != nil || len(b) != 32 || one == two {
		t.Errorf("tokens must be 32 random bytes in base64url and differ (length %d, %v)", len(b), err)
	}
	if got := call(t, l, requestLine(one, "s1", other)); got != "{\"ok\":true}\n" {
		t.Errorf("right token: reply %q, want the handler's JSON on one line", got)
	}
	c := receive(t, calls, "the handler")
	if c.session != "s1" || c.ev.Name != "Stop" || string(c.ev.Raw) != other {
		t.Errorf("handler got session %q, event %q, raw %s", c.session, c.ev.Name, c.ev.Raw)
	}

	refused := map[string]string{
		"wrong token":          requestLine("nonsense", "s1", other),
		"empty token":          requestLine("", "s1", other),
		"token of another one": requestLine(two, "s1", other),
		"forgotten token":      requestLine(gone, "s3", other),
		"unknown session":      requestLine(one, "nobody", other),
		"token as session id":  requestLine("x", one, other),
		"token in session id":  requestLine("", one+"y", other),
		"not JSON":             "nonsense " + one + "\n",
		"empty line":           "\n",
		"no event":             fmt.Sprintf(`{"token":%q,"session_id":"s1"}`+"\n", one),
		"event not an object":  requestLine(one, "s1", `"private-marker"`),
		"event without a name": requestLine(one, "s1", `{"detail":"private-marker"}`),
	}
	for name, line := range refused {
		if got := call(t, l, line); got != "{}\n" {
			t.Errorf("%s: reply %q, want {}", name, got)
		}
	}
	if len(calls) != 0 {
		t.Errorf("%d refused calls reached the handler", len(calls))
	}
	if n := strings.Count(logs.String(), "hook call refused"); n != len(refused) {
		t.Errorf("%d log lines for %d refusals", n, len(refused))
	}
	for _, secret := range []string{one, two, gone, "private-marker"} {
		if strings.Contains(logs.String(), secret) {
			t.Error("a token or an event is in the log")
		}
	}

	renewed := issue(t, s, "s1")
	if got := call(t, l, requestLine(one, "s1", other)); got != "{}\n" {
		t.Errorf("replaced token: reply %q, want {}", got)
	}
	if got := call(t, l, requestLine(renewed, "s1", other)); got != "{\"ok\":true}\n" {
		t.Errorf("new token: reply %q", got)
	}
}

func TestNoHandlerAndBadHandlerAnswersGiveEmptyReply(t *testing.T) {
	s, l, _ := newServer(t, nil, nil)
	token := issue(t, s, "s1")
	line := requestLine(token, "s1", other)
	if got := call(t, l, line); got != "{}\n" {
		t.Errorf("no handler: reply %q", got)
	}
	for name, h := range map[string]handlerFunc{
		"error": func(context.Context, string, agent.HookEvent) ([]byte, error) {
			return []byte(`{"a":1}`), errors.New("failed")
		},
		"nothing":  func(context.Context, string, agent.HookEvent) ([]byte, error) { return nil, nil },
		"not JSON": func(context.Context, string, agent.HookEvent) ([]byte, error) { return []byte("{"), nil },
	} {
		s.SetHandler(h)
		if got := call(t, l, line); got != "{}\n" {
			t.Errorf("%s: reply %q, want {}", name, got)
		}
	}
}

func TestPermissionCallWaitsForTheHandler(t *testing.T) {
	clk := clock.NewFake(time.Now())
	entered, release := make(chan seen, 1), make(chan struct{})
	s, l, _ := newServer(t, clk, blocking(entered, release))
	c := send(t, l, requestLine(issue(t, s, "s1"), "s1", permission))
	call := receive(t, entered, "the handler")

	clk.Advance(24 * time.Hour)
	c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, err := c.Read(make([]byte, 16)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a waiting permission call was answered after a day: %d bytes, %v", n, err)
	}
	if call.ctx.Err() != nil {
		t.Fatal("the context of a waiting permission call ended")
	}

	c.SetReadDeadline(time.Now().Add(wait))
	close(release)
	if got := readReply(t, c); got != "{\"done\":true}\n" {
		t.Errorf("reply %q, want the handler's", got)
	}
}

func TestOtherEventsGetFourSeconds(t *testing.T) {
	clk := clock.NewFake(time.Now())
	entered := make(chan seen, 1)
	s, l, _ := newServer(t, clk, blocking(entered, nil))
	c := send(t, l, requestLine(issue(t, s, "s1"), "s1", other))
	call := receive(t, entered, "the handler")
	clk.Advance(4 * time.Second)
	if got := readReply(t, c); got != "{}\n" {
		t.Errorf("reply %q, want {}", got)
	}
	receive(t, call.ctx.Done(), "the handler's context to end")
}

func TestDisconnectEndsTheContext(t *testing.T) {
	entered := make(chan seen, 1)
	s, l, _ := newServer(t, nil, blocking(entered, nil))
	c := send(t, l, requestLine(issue(t, s, "s1"), "s1", permission))
	call := receive(t, entered, "the handler")
	c.Close()
	receive(t, call.ctx.Done(), "the handler's context to end")
}

func TestCloseAnswersEveryWaitingCall(t *testing.T) {
	entered := make(chan seen, 3)
	s, l, _ := newServer(t, nil, blocking(entered, nil))
	token := issue(t, s, "s1")
	var waiting []net.Conn
	for range 3 {
		waiting = append(waiting, send(t, l, requestLine(token, "s1", permission)))
		receive(t, entered, "the handler")
	}
	waiting = append(waiting, send(t, l, `{"token":`)) // still sending its request

	start := time.Now()
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	// The half-sent call may not be accepted yet, so it may end without a reply.
	for _, c := range waiting[:3] {
		if got := readReply(t, c); got != "{}\n" {
			t.Errorf("reply %q, want {}", got)
		}
	}
	if line, err := bufio.NewReader(waiting[3]).ReadString('\n'); err == nil && line != "{}\n" {
		t.Errorf("half-sent request: reply %q, want {}", line)
	}
	if err := receive(t, closed, "Close"); err != nil {
		t.Errorf("Close: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Close took %v, want at most 2s", d)
	}
	if err := s.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestCloseDoesNotWaitForAStuckHandler(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	s, l, _ := newServer(t, nil, handlerFunc(func(context.Context, string, agent.HookEvent) ([]byte, error) {
		entered <- struct{}{}
		<-release
		return []byte(`{"late":true}`), nil
	}))
	c := send(t, l, requestLine(issue(t, s, "s1"), "s1", permission))
	receive(t, entered, "the handler")
	start := time.Now()
	s.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Close took %v, want at most 2s", d)
	}
	if got := readReply(t, c); got != "{}\n" {
		t.Errorf("reply %q, want {}", got)
	}
}

func TestSlowAndOversizedRequestsAreDropped(t *testing.T) {
	clk := clock.NewFake(time.Now())
	var calls atomic.Int64
	s, l, logs := newServer(t, clk, handlerFunc(func(context.Context, string, agent.HookEvent) ([]byte, error) {
		calls.Add(1)
		return []byte(`{"ok":true}`), nil
	}))
	token := issue(t, s, "s1")
	head := fmt.Sprintf(`{"token":%q,"session_id":"s1","event":{"hook_event_name":"Stop","pad":"`, token)

	slow := send(t, l, head)
	for deadline := time.Now().Add(wait); clk.Pending() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the server set no time limit for the request")
		}
	}
	clk.Advance(5 * time.Second)
	if got := readReply(t, slow); got != "{}\n" {
		t.Errorf("slow request: reply %q, want {}", got)
	}

	// Exactly as much as the server reads before it gives up, so nothing stays unread.
	big := send(t, l, head+strings.Repeat("a", hook.MaxRequestBytes+4096-len(head)))
	if got := readReply(t, big); got != "{}\n" {
		t.Errorf("oversized request: reply %q, want {}", got)
	}

	if calls.Load() != 0 {
		t.Error("a dropped request reached the handler")
	}
	if got := call(t, l, requestLine(token, "s1", other)); got != "{\"ok\":true}\n" {
		t.Errorf("after the dropped requests: reply %q", got)
	}
	for _, reason := range []string{"request too slow", "request too large"} {
		if !strings.Contains(logs.String(), reason) {
			t.Errorf("no log line says %q", reason)
		}
	}
	if strings.Contains(logs.String(), token) {
		t.Error("the token is in the log")
	}
}

func TestRequestOfExactlyTheLimitIsAccepted(t *testing.T) {
	s, l, _ := newServer(t, nil, handlerFunc(func(context.Context, string, agent.HookEvent) ([]byte, error) {
		return []byte(`{"ok":true}`), nil
	}))
	event := `{"hook_event_name":"Stop","pad":""}`
	short := requestLine(issue(t, s, "s1"), "s1", event)
	pad := strings.Repeat("a", hook.MaxRequestBytes-(len(short)-1))
	line := strings.Replace(short, `"pad":""`, `"pad":"`+pad+`"`, 1)
	if !json.Valid([]byte(line)) || len(line) != hook.MaxRequestBytes+1 {
		t.Fatalf("test line has %d bytes", len(line))
	}
	if got := call(t, l, line); got != "{\"ok\":true}\n" {
		t.Errorf("reply %q", got)
	}
}

func TestOpenCallLimits(t *testing.T) {
	entered, release := make(chan seen, 300), make(chan struct{})
	s, l, _ := newServer(t, nil, blocking(entered, release))
	var waiting []net.Conn
	open := func(line string) {
		waiting = append(waiting, send(t, l, line))
		receive(t, entered, "the handler")
	}

	lines := make([]string, 9)
	for i := range lines {
		id := fmt.Sprintf("s%d", i)
		lines[i] = requestLine(issue(t, s, id), id, permission)
	}
	for range 32 {
		open(lines[0])
	}
	if got := call(t, l, lines[0]); got != "{}\n" {
		t.Errorf("33rd call of one session: reply %q, want {}", got)
	}
	// The refused call leaves the total only once its connection is closed.
	time.Sleep(200 * time.Millisecond)
	for i := 1; i < 8; i++ {
		for range 32 {
			open(lines[i])
		}
	}
	// Nothing is written: the server answers a call over the total without reading it.
	over := dial(t, l)
	if got := readReply(t, over); got != "{}\n" {
		t.Errorf("257th call: reply %q, want {}", got)
	}
	if len(entered) != 0 {
		t.Error("a call over a limit reached the handler")
	}

	close(release)
	for _, c := range waiting {
		if got := readReply(t, c); got != "{\"done\":true}\n" {
			t.Fatalf("waiting call: reply %q", got)
		}
		c.Close()
	}
	// The slots are free again, shortly after the replies.
	loc, err := platform.CurrentLocal()
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
		c, err := loc.Dial(l.Hook)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		c.SetDeadline(time.Now().Add(wait))
		_, _ = c.Write([]byte(lines[8])) // fails if the server refused and closed first
		got, _ := bufio.NewReader(c).ReadString('\n')
		c.Close()
		if got == "{\"done\":true}\n" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no free slot after every call ended: reply %q", got)
		}
	}
}
