//go:build integration

package reconnect_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

func call(t testing.TB, c *client.Client, method string, params any) json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, nil)
	if err != nil {
		var ce *client.CallError
		if errors.As(err, &ce) {
			t.Fatalf("%s: %v (code %q)", method, err, ce.DataCode)
		}
		t.Fatalf("%s: %v", method, err)
	}
	return raw
}

func decode(t testing.TB, what string, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s result: %v", what, err)
	}
}

// terminalModule is the one module the daemon registers for the terminal service and its
// data channel (wire_terminal.go); the harness does not start it by default.
func terminalModule(t testing.TB) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderTerminal {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at OrderTerminal, want exactly 1 (wire_terminal.go)", len(found))
	}
	return found[0]
}

// scanLines reads the complete lines of b: the child's pid line and its numbered lines.
// A trailing partial line is ignored (the seam between replay and live may fall inside
// one); any other line is an error. Failure text holds counts, never terminal bytes.
func scanLines(b []byte) (pid int, nums []int, err error) {
	parts := strings.Split(string(b), "\n")
	for i, raw := range parts[:len(parts)-1] {
		line := strings.TrimSuffix(raw, "\r") // the PTY turns \n into \r\n
		switch {
		case strings.HasPrefix(line, "pid="):
			if pid != 0 || len(nums) != 0 {
				return 0, nil, fmt.Errorf("line %d: a pid line that is not the first line", i)
			}
			if pid, err = strconv.Atoi(line[4:]); err != nil || pid <= 0 {
				return 0, nil, fmt.Errorf("line %d: unreadable pid line", i)
			}
		case len(line) == 7 && line[0] == 'L':
			n, err := strconv.Atoi(line[1:])
			if err != nil {
				return 0, nil, fmt.Errorf("line %d: unreadable numbered line", i)
			}
			nums = append(nums, n)
		default:
			return 0, nil, fmt.Errorf("line %d: neither the pid line nor a numbered line (%d bytes)", i, len(line))
		}
	}
	return pid, nums, nil
}

// contiguousLines reports a duplicated, missing or out-of-order numbered line in nums,
// which must be 1, 2, 3, ... (the scrollback holds the child's whole output).
func contiguousLines(nums []int) error {
	for i, n := range nums {
		if n != i+1 {
			return fmt.Errorf("line %d of the stream is number %d, want %d (duplicated, missing or reordered)", i, n, i+1)
		}
	}
	return nil
}

// attachment is what one re-attach delivered: replay bytes first, then live ones.
type attachment struct {
	ch        *client.Channel
	buf       []byte
	replay    int       // replay_bytes of terminal.attach
	firstLive time.Time // when the first byte past the replay arrived
}

func attachTerminal(t *testing.T, c *client.Client, tid string) *attachment {
	t.Helper()
	var res struct {
		ReplayBytes int `json:"replay_bytes"`
	}
	decode(t, "terminal.attach", call(t, c, "terminal.attach",
		map[string]any{"terminal_id": tid, "cols": 80, "rows": 24, "replay": true}), &res)
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	ch, err := c.OpenChannel(ctx, "terminal", tid)
	if err != nil {
		t.Fatalf("OpenChannel(terminal): %v", err)
	}
	return &attachment{ch: ch, replay: res.ReplayBytes}
}

// readUntil reads until done reports true for the bytes so far, noting when the first live
// byte arrived. Failures name byte counts only.
func (a *attachment) readUntil(t *testing.T, what string, done func(buf []byte) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	for !done(a.buf) {
		p, err := a.ch.Read(ctx)
		if err != nil {
			t.Fatalf("%s: terminal channel ended (%v) after %d bytes (replay_bytes %d)", what, err, len(a.buf), a.replay)
		}
		a.buf = append(a.buf, p...)
		if a.firstLive.IsZero() && len(a.buf) > a.replay {
			a.firstLive = time.Now()
		}
	}
}

// readLive reads until the first live byte is in.
func (a *attachment) readLive(t *testing.T) {
	t.Helper()
	a.readUntil(t, "waiting for the first live byte", func(b []byte) bool { return len(b) > a.replay })
}

// readLines reads until n line ends lie past the replay bytes.
func (a *attachment) readLines(t *testing.T, n int) {
	t.Helper()
	a.readUntil(t, "reading live lines", func(b []byte) bool {
		return len(b) > a.replay && bytes.Count(b[a.replay:], []byte("\n")) >= n
	})
}

// verify is the exact terminal assertion for one attachment: the pid is the one of the
// first attachment, the numbered lines of replay and live together are 1, 2, 3, ... with
// none duplicated or missing (the seam included), and the replay holds every line the
// previous attachment showed. It returns the highest line number seen.
func (a *attachment) verify(t *testing.T, wantPid *int, prevMax int) int {
	t.Helper()
	pid, nums, err := scanLines(a.buf)
	if err != nil {
		t.Fatalf("terminal stream: %v", err)
	}
	if pid == 0 || len(nums) == 0 {
		t.Fatalf("terminal stream of %d bytes holds no pid line or no numbered line", len(a.buf))
	}
	if err := contiguousLines(nums); err != nil {
		t.Fatalf("terminal stream (replay %d bytes, then live): %v", a.replay, err)
	}
	if *wantPid == 0 {
		*wantPid = pid
	} else if pid != *wantPid {
		t.Fatalf("the terminal's process changed: pid line %d, first attachment had %d", pid, *wantPid)
	}
	_, replayed, err := scanLines(a.buf[:a.replay])
	if err != nil {
		t.Fatalf("terminal replay: %v", err)
	}
	if len(replayed) < prevMax {
		t.Fatalf("replay holds %d numbered lines but the previous attachment had already shown %d: output lost across the drop", len(replayed), prevMax)
	}
	return nums[len(nums)-1]
}
