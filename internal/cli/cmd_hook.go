package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/ctl"
)

func init() {
	Register(Command{Name: "hook", Summary: "internal: called by agent hooks (hook <agent> <session_id>)", Run: runHook, Hidden: true})
}

const (
	// hookMaxEvent caps the event read from stdin.
	hookMaxEvent  = 8 << 20
	// hookDialLimit is how long the daemon has to accept the connection.
	hookDialLimit = time.Second
	// hookLimit bounds the whole call of every event but hookWaitEvent.
	hookLimit     = 4 * time.Second
	// hookWaitEvent is the event whose reply a person gives, so it has no time limit.
	hookWaitEvent = "PermissionRequest"
)

// The reasons printed for debugging are fixed texts, so that none can carry the token, a
// part of the event or a part of the reply.
var (
	errHookUsage    = errors.New("expected an agent and a session id")
	errHookRead     = errors.New("cannot read the event")
	errHookTooLarge = errors.New("the event is too large")
	errHookEvent    = errors.New("the event is not a JSON object")
	errHookToken    = errors.New("no token in the environment")
	errHookLayout   = errors.New("cannot find the hook endpoint")
	errHookDial     = errors.New("the daemon is not reachable")
	errHookSend     = errors.New("cannot send the event")
	errHookReceive  = errors.New("the connection broke before the reply")
	errHookReply    = errors.New("the reply is not a JSON object")
	errHookTime     = errors.New("the time limit passed")
	errHookSignal   = errors.New("stopped by a signal")
)

// runHook forwards one hook event from stdin to the daemon and prints the reply.
func runHook(args []string, stdout, stderr io.Writer) int {
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return hookCommand(stop, args, os.Stdin, stdout, stderr)
}

// hookCommand prints the daemon's reply as received, or the empty reply, which leaves the
// agent to go on as if no hook had run. It always exits 0, so that it never blocks the
// agent. A done stop means the process was told to end.
func hookCommand(stop context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	reply, err := hookExchange(stop, args, stdin)
	if err != nil {
		if os.Getenv(brand.EnvPrefix+"HOOK_DEBUG") == "1" {
			fmt.Fprintf(stderr, "%s hook: %v\n", brand.CLIBinary, err)
		}
		fmt.Fprintln(stdout, "{}")
		return 0
	}
	stdout.Write(reply)
	return 0
}

// hookExchange runs hookForward until it answers, the time limit passes or stop is done.
// A read of stdin cannot be interrupted, so the goroutine is left behind then; it ends
// with the process, which exits right after.
func hookExchange(stop context.Context, args []string, stdin io.Reader) ([]byte, error) {
	ctx, cancel := context.WithCancel(stop)
	defer cancel()
	limit := time.AfterFunc(hookLimit, cancel)
	defer limit.Stop()

	type answer struct {
		reply []byte
		err   error
	}
	done := make(chan answer, 1)
	go func() {
		reply, err := hookForward(ctx, limit, args, stdin)
		done <- answer{reply, err}
	}()
	select {
	case a := <-done:
		if a.err == nil || ctx.Err() == nil {
			return a.reply, a.err
		}
	case <-ctx.Done():
	}
	if stop.Err() != nil {
		return nil, errHookSignal
	}
	return nil, errHookTime
}

// hookForward sends the event of stdin to the hook endpoint and returns the reply line. It
// stops limit once the event turns out to be one that waits.
func hookForward(ctx context.Context, limit *time.Timer, args []string, stdin io.Reader) ([]byte, error) {
	if len(args) != 2 || args[1] == "" {
		return nil, errHookUsage
	}
	event, err := io.ReadAll(io.LimitReader(stdin, hookMaxEvent+1))
	switch {
	case err != nil:
		return nil, errHookRead
	case len(event) > hookMaxEvent:
		return nil, errHookTooLarge
	case !hookIsObject(event):
		return nil, errHookEvent
	}
	var head struct {
		Name string `json:"hook_event_name"`
	}
	// A name that is not a string leaves head empty, so the event keeps the time limit.
	if json.Unmarshal(event, &head) == nil && head.Name == hookWaitEvent {
		limit.Stop()
	}
	token := os.Getenv(brand.EnvPrefix + "HOOK_TOKEN")
	if token == "" {
		return nil, errHookToken
	}

	// The encoder compacts the event, so the request is one line.
	var req bytes.Buffer
	enc := json.NewEncoder(&req)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		Token     string          `json:"token"`
		SessionID string          `json:"session_id"`
		Event     json.RawMessage `json:"event"`
	}{token, args[1], event}); err != nil {
		return nil, errHookEvent
	}

	layout, err := statusLayout()
	if err != nil {
		return nil, errHookLayout
	}
	dialCtx, cancel := context.WithTimeout(ctx, hookDialLimit)
	defer cancel()
	c, err := ctl.Dial(dialCtx, layout.Hook)
	if err != nil {
		return nil, errHookDial
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()

	if _, err := c.Write(req.Bytes()); err != nil {
		return nil, errHookSend
	}
	reply, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errHookReceive
	}
	if !hookIsObject(reply) {
		return nil, errHookReply
	}
	return reply, nil
}

// hookIsObject reports whether data is exactly one JSON object, white space aside.
func hookIsObject(data []byte) bool {
	data = bytes.TrimSpace(data)
	return len(data) > 0 && data[0] == '{' && json.Valid(data)
}
