package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	_ "github.com/shipafk/shipafk/internal/platform/all"
)

// The token and the marker must never show in any output, so no failure message of this
// file prints them, the request or stderr.
const (
	hookTestToken   = "hook-test-token-Zm9vYmFyYmF6cXV4"
	hookTestMarker  = "hook-test-marker-5d1e7c"
	hookTestSession = "11111111-2222-4333-8444-555555555555"
)

var hookTestSeq atomic.Int64

// hookTestEnv points the layout of the current user at a new folder and returns it. The
// folder is short, so that the socket path fits, and the user name is new, so that the
// Windows pipe is not that of a real daemon.
func hookTestEnv(t *testing.T) string {
	t.Helper()
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = ""
	}
	home, err := os.MkdirTemp(root, "hk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("LOCALAPPDATA", "")
	t.Setenv("USERNAME", fmt.Sprintf("hooktest%d-%d", os.Getpid(), hookTestSeq.Add(1)))
	t.Setenv(brand.EnvPrefix+"HOOK_TOKEN", hookTestToken)
	t.Setenv(brand.EnvPrefix+"HOOK_DEBUG", "")
	return home
}

// hookTestServe listens on the hook endpoint of the environment. respond gets each request
// line and its connection; done is closed when the test ends. The connection stays open
// after respond returns until the caller closes it, unless respond closed it.
func hookTestServe(t *testing.T, respond func(c net.Conn, request []byte, done <-chan struct{})) {
	t.Helper()
	l, err := statusLayout()
	if err != nil {
		t.Fatal(err)
	}
	loc, err := platform.CurrentLocal()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := loc.Listen(l.Hook)
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		conns []net.Conn
		wg    sync.WaitGroup
	)
	done := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				r := bufio.NewReader(c)
				line, err := r.ReadBytes('\n')
				if err != nil {
					return
				}
				respond(c, line, done)
				io.Copy(io.Discard, r)
			}()
		}
	}()
	t.Cleanup(func() {
		close(done)
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
}

func hookTestAnswer(reply string) func(net.Conn, []byte, <-chan struct{}) {
	return func(c net.Conn, _ []byte, _ <-chan struct{}) { io.WriteString(c, reply) }
}

func hookTestAnswerAfter(wait time.Duration, reply string) func(net.Conn, []byte, <-chan struct{}) {
	return func(c net.Conn, _ []byte, done <-chan struct{}) {
		select {
		case <-time.After(wait):
			io.WriteString(c, reply)
		case <-done:
		}
	}
}

func hookTestEvent(name string) string {
	return fmt.Sprintf("{\n  \"hook_event_name\": %q,\n  \"prompt\": \"%s <a&b>\"\n}\n", name, hookTestMarker)
}

func hookTestRun(stdin string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = hookCommand(context.Background(), []string{"agent", hookTestSession}, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func hookTestWantEmpty(t *testing.T, code int, stdout, stderr string) {
	t.Helper()
	if code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if stdout != "{}\n" {
		t.Errorf("stdout is not the empty reply (%d bytes)", len(stdout))
	}
	if stderr != "" {
		t.Errorf("stderr has %d bytes, want none", len(stderr))
	}
}

func TestM14_S7_replyIsPrintedByteForByte(t *testing.T) {
	hookTestEnv(t)
	const reply = "{ \"hookSpecificOutput\" : {\"x\":\"<a&b> é \\u00e9\"},\"n\":1.50 }\n"
	requests := make(chan []byte, 1)
	hookTestServe(t, func(c net.Conn, request []byte, _ <-chan struct{}) {
		requests <- request
		io.WriteString(c, reply)
	})

	code, stdout, stderr := hookTestRun(hookTestEvent("Stop"))
	if code != 0 || stdout != reply || stderr != "" {
		t.Fatalf("code %d, stdout %q, %d bytes of stderr; want 0, the reply and none", code, stdout, len(stderr))
	}

	var request []byte
	select {
	case request = <-requests:
	default:
		t.Fatal("the server got no request")
	}
	if bytes.Count(request, []byte("\n")) != 1 {
		t.Error("the request is not one line")
	}
	var got struct {
		Token     string          `json:"token"`
		SessionID string          `json:"session_id"`
		Event     json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(request, &got); err != nil {
		t.Fatal("the request is not JSON")
	}
	if got.Token != hookTestToken || got.SessionID != hookTestSession {
		t.Error("the request does not carry the token and the session id")
	}
	var want bytes.Buffer
	if err := json.Compact(&want, []byte(hookTestEvent("Stop"))); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Event, want.Bytes()) {
		t.Error("the request does not carry the event")
	}
}

func TestM14_S7_deadDaemonPrintsTheEmptyReply(t *testing.T) {
	hookTestEnv(t)
	for _, name := range []string{"Stop", hookWaitEvent} {
		code, stdout, stderr := hookTestRun(hookTestEvent(name))
		hookTestWantEmpty(t, code, stdout, stderr)
	}
}

func TestM14_S7_missingTokenPrintsTheEmptyReplyAndSendsNothing(t *testing.T) {
	hookTestEnv(t)
	var calls atomic.Int64
	hookTestServe(t, func(c net.Conn, _ []byte, _ <-chan struct{}) {
		calls.Add(1)
		io.WriteString(c, "{\"a\":1}\n")
	})
	t.Setenv(brand.EnvPrefix+"HOOK_TOKEN", "")

	code, stdout, stderr := hookTestRun(hookTestEvent("Stop"))
	hookTestWantEmpty(t, code, stdout, stderr)
	if n := calls.Load(); n != 0 {
		t.Errorf("%d requests reached the server, want none", n)
	}
}

func TestM14_S7_brokenReplyPrintsTheEmptyReply(t *testing.T) {
	for name, reply := range map[string]string{
		"text":      "not json\n",
		"array":     "[1]\n",
		"string":    "\"x\"\n",
		"null":      "null\n",
		"truncated": "{\"a\":\n",
		"two":       "{} {}\n",
		"blank":     "\n",
	} {
		t.Run(name, func(t *testing.T) {
			hookTestEnv(t)
			hookTestServe(t, hookTestAnswer(reply))
			code, stdout, stderr := hookTestRun(hookTestEvent("Stop"))
			hookTestWantEmpty(t, code, stdout, stderr)
		})
	}
	for name, partial := range map[string]string{"closedWithoutReply": "", "closedMidReply": "{\"a\""} {
		t.Run(name, func(t *testing.T) {
			hookTestEnv(t)
			hookTestServe(t, func(c net.Conn, _ []byte, _ <-chan struct{}) {
				io.WriteString(c, partial)
				c.Close()
			})
			code, stdout, stderr := hookTestRun(hookTestEvent("Stop"))
			hookTestWantEmpty(t, code, stdout, stderr)
		})
	}
}

func TestM14_S7_badInputPrintsTheEmptyReply(t *testing.T) {
	hookTestEnv(t)
	hookTestServe(t, hookTestAnswer("{\"a\":1}\n"))
	tooLarge := `{"prompt":"` + strings.Repeat("a", hookMaxEvent) + `"}`
	for name, stdin := range map[string]string{"empty": "", "text": hookTestMarker, "array": "[1]", "tooLarge": tooLarge} {
		t.Run(name, func(t *testing.T) {
			code, stdout, stderr := hookTestRun(stdin)
			hookTestWantEmpty(t, code, stdout, stderr)
		})
	}
	for name, args := range map[string][]string{"none": nil, "noSession": {"agent"}, "emptySession": {"agent", ""}} {
		t.Run(name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := hookCommand(context.Background(), args, strings.NewReader(hookTestEvent("Stop")), &out, &errOut)
			hookTestWantEmpty(t, code, out.String(), errOut.String())
		})
	}
}

func TestM14_S7_stopPrintsTheEmptyReply(t *testing.T) {
	hookTestEnv(t)
	arrived := make(chan struct{}, 1)
	hookTestServe(t, func(net.Conn, []byte, <-chan struct{}) { arrived <- struct{}{} })

	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-arrived:
		case <-time.After(2 * time.Second):
		}
		cancel()
	}()
	var out, errOut bytes.Buffer
	code := hookCommand(stop, []string{"agent", hookTestSession}, strings.NewReader(hookTestEvent(hookWaitEvent)), &out, &errOut)
	hookTestWantEmpty(t, code, out.String(), errOut.String())
}

func TestM14_S7_permissionCallWaitsForTheReply(t *testing.T) {
	const reply = "{\"hookSpecificOutput\":{}}\n"
	// The second wait is past the limit of every other event.
	for _, wait := range []time.Duration{3 * time.Second, hookLimit + time.Second} {
		t.Run(wait.String(), func(t *testing.T) {
			hookTestEnv(t)
			hookTestServe(t, hookTestAnswerAfter(wait, reply))
			code, stdout, stderr := hookTestRun(hookTestEvent(hookWaitEvent))
			if code != 0 || stdout != reply || stderr != "" {
				t.Errorf("code %d, stdout %q, %d bytes of stderr; want 0, the reply and none", code, stdout, len(stderr))
			}
		})
	}
}

func TestM14_S7_otherEventGivesUpAtTheLimit(t *testing.T) {
	hookTestEnv(t)
	hookTestServe(t, func(net.Conn, []byte, <-chan struct{}) {})

	start := time.Now()
	code, stdout, stderr := hookTestRun(hookTestEvent("PreToolUse"))
	took := time.Since(start)
	hookTestWantEmpty(t, code, stdout, stderr)
	// The agent gives a hook 5 seconds, so the command has to be done before that.
	if took < 4*time.Second-100*time.Millisecond || took >= 5*time.Second {
		t.Errorf("gave up after %v, want 4s", took)
	}
}

func TestM14_S7_tokenAndEventAreWrittenNowhere(t *testing.T) {
	for name, c := range map[string]struct{ stdin, reply string }{
		"answered":    {hookTestEvent("Stop"), "{}\n"},
		"deadDaemon":  {hookTestEvent("Stop"), ""},
		"brokenReply": {hookTestEvent("Stop"), "nope\n"},
		"badEvent":    {hookTestMarker, "{}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			home := hookTestEnv(t)
			t.Setenv(brand.EnvPrefix+"HOOK_DEBUG", "1")
			if c.reply != "" {
				hookTestServe(t, hookTestAnswer(c.reply))
			}
			code, stdout, stderr := hookTestRun(c.stdin)
			if code != 0 {
				t.Errorf("exit code %d, want 0", code)
			}
			if name != "answered" && stderr == "" {
				t.Error("debugging is on and stderr has no reason")
			}
			for _, secret := range []string{hookTestToken, hookTestMarker} {
				if strings.Contains(stdout, secret) || strings.Contains(stderr, secret) {
					t.Error("the output holds the token or the event text")
				}
			}
			err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
				if err != nil || !d.Type().IsRegular() {
					return err
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				if bytes.Contains(data, []byte(hookTestToken)) || bytes.Contains(data, []byte(hookTestMarker)) {
					t.Errorf("%s holds the token or the event text", path)
				}
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
}
