package hook

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
)

// fuzzToken is the token of session s1. It is fixed, so that a saved input stays valid.
const fuzzToken = "fixture-hook-token-0123456789abcdefghijklmn"

// fuzzConn is a caller that sends data. After a whole line it stays connected until it is
// closed; without one it hangs up. answer only reads, sets read deadlines and is closed
// here, so no socket or pipe is needed.
type fuzzConn struct {
	net.Conn
	data   *bytes.Reader
	stay   bool
	closed chan struct{}
}

func (c *fuzzConn) Read(p []byte) (int, error) {
	if c.data.Len() > 0 {
		return c.data.Read(p)
	}
	if c.stay {
		<-c.closed
	}
	return 0, io.EOF
}

func (c *fuzzConn) SetReadDeadline(time.Time) error { return nil }

type fuzzHandler struct{ calls atomic.Int64 }

func (h *fuzzHandler) Hook(context.Context, string, agent.HookEvent) ([]byte, error) {
	h.calls.Add(1)
	return []byte(`{"reached":true}`), nil
}

// FuzzHookRequest gives any bytes to the server as one caller's request. The handler runs
// only for a request line with the session's own token, and the token is never logged.
func FuzzHookRequest(f *testing.F) {
	line := func(token, session, event string) string {
		b, err := json.Marshal(map[string]any{"token": token, "session_id": session, "event": json.RawMessage(event)})
		if err != nil {
			f.Fatal(err)
		}
		return string(b) + "\n"
	}
	const stop = `{"hook_event_name":"Stop"}`
	good := line(fuzzToken, "s1", stop)
	for _, s := range []string{
		good,
		good + good,
		strings.TrimSuffix(good, "\n"),
		line(fuzzToken, "s1", `{"hook_event_name":"PermissionRequest","detail":"x"}`),
		line(fuzzToken[1:], "s1", stop),
		line(fuzzToken+"x", "s1", stop),
		line("", "s1", stop),
		line(fuzzToken, "s2", stop),
		line("x", fuzzToken, stop),
		line("", fuzzToken+"y", stop),
		line(fuzzToken, "s1", `{}`),
		line(fuzzToken, "s1", `"Stop"`),
		line(fuzzToken, "s1", `null`),
		`{"token":"` + fuzzToken + `","session_id":"s1"}` + "\n",
		`{"session_id":"s1","event":` + stop + "}\n",
		"", "\n", "null\n", "[]\n", "{\n", strings.Repeat("[", 20000) + "\n",
	} {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		defer time.AfterFunc(30*time.Second, func() { panic("fuzz: the hook request did not return") }).Stop()

		var logs bytes.Buffer
		var logMu sync.Mutex
		s := New(Config{
			Logger: slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
				logMu.Lock()
				defer logMu.Unlock()
				return logs.Write(p)
			}), nil)),
			Clock: clock.NewFake(time.Unix(0, 0)), // no time limit fires by itself
		})
		defer s.cancel()
		h := &fuzzHandler{}
		s.SetHandler(h)
		s.tokens["s1"] = sha256.Sum256([]byte(fuzzToken))

		// What the request must be to have the right to the handler.
		first, _, whole := bytes.Cut(data, []byte("\n"))
		var req request
		var event struct {
			Name string `json:"hook_event_name"`
		}
		allowed := whole && len(first) <= MaxRequestBytes && json.Unmarshal(first, &req) == nil &&
			req.SessionID == "s1" && req.Token == fuzzToken &&
			json.Unmarshal(req.Event, &event) == nil && event.Name != ""

		c := &fuzzConn{data: bytes.NewReader(data), stay: whole, closed: make(chan struct{})}
		ctx, cancel := context.WithCancel(s.ctx)
		defer cancel()
		var watch sync.WaitGroup
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		reply := s.answer(ctx, cancel, c, &watch)
		runtime.ReadMemStats(&after)
		close(c.closed)
		watch.Wait()
		s.wg.Wait() // the handler's goroutine
		if got, limit := after.TotalAlloc-before.TotalAlloc, uint64(16<<20)+256*uint64(len(data)); got > limit {
			t.Errorf("a request of %d bytes allocated %d bytes, limit %d", len(data), got, limit)
		}

		want, calls := "{}\n", int64(0)
		if allowed {
			want, calls = "{\"reached\":true}\n", 1
		}
		if got := h.calls.Load(); got != calls {
			t.Fatalf("the handler ran %d times for a request of %d bytes, want %d", got, len(data), calls)
		}
		if string(reply) != want {
			t.Fatalf("reply of %d bytes, want %q", len(reply), want)
		}
		if len(s.perSession) != 0 {
			t.Fatal("an answered call still counts against its session")
		}
		logMu.Lock()
		defer logMu.Unlock()
		if strings.Contains(logs.String(), fuzzToken) {
			t.Fatal("the session token is in the log")
		}
	})
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

// endless is a caller that never ends its line.
type endless struct{ read int }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	e.read += len(p)
	return len(p), nil
}

// Too long for a fuzz seed: a line without an end is given up at the limit, not buffered on.
func TestReadLineStopsAtTheLimit(t *testing.T) {
	src := &endless{}
	line, err := readLine(bufio.NewReader(src))
	if line != nil || !errors.Is(err, errTooLarge) {
		t.Fatalf("readLine returned %d bytes and %v, want errTooLarge", len(line), err)
	}
	if src.read > MaxRequestBytes+2*4096 {
		t.Errorf("readLine read %d bytes of an endless line, limit %d", src.read, MaxRequestBytes)
	}
}
