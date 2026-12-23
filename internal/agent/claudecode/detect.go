package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/integration"
)

const (
	program    = "claude"  // the name of the agent's program
	minVersion = "2.1.295" // the oldest version the adapter works with

	commandTimeout = 10 * time.Second // how long a command may run before it is killed
	pipeWait       = 2 * time.Second  // how long a finished command's output pipe may stay open
	detectTTL      = 60 * time.Second // how long a successful Detect is remembered
	maxOutput      = 64 << 10         // output kept from a command; the rest is dropped
)

var versionPattern = regexp.MustCompile(`\d+\.\d+\.\d+`)

// detectCache holds what Detect remembers between calls.
type detectCache struct {
	mu    sync.Mutex
	found agent.Installation
	until time.Time // zero until a Detect succeeded
}

// Detect finds the installation. It fails with agent.ErrMissing when there is no program
// that reports a version, and with agent.ErrTooOld below minVersion. A success is
// remembered for detectTTL.
func (a *Adapter) Detect(ctx context.Context) (agent.Installation, error) {
	a.cache.mu.Lock()
	found, fresh := a.cache.found, a.opts.Clock.Now().Before(a.cache.until)
	a.cache.mu.Unlock()
	if fresh {
		return found, nil
	}

	path, ok := a.find()
	if !ok {
		return agent.Installation{}, agent.ErrMissing
	}
	r, err := a.run(ctx, nil, path, "--version")
	if err != nil {
		return agent.Installation{}, err
	}
	switch {
	case r.startErr != nil:
		return agent.Installation{}, fmt.Errorf("%w: the program could not be started", agent.ErrMissing)
	case r.timedOut:
		return agent.Installation{}, fmt.Errorf("claudecode: the version command timed out after %s", commandTimeout)
	case r.exit != 0:
		return agent.Installation{}, fmt.Errorf("%w: the version command exited with code %d", agent.ErrMissing, r.exit)
	}
	version := versionPattern.FindString(string(r.out))
	if version == "" {
		return agent.Installation{}, fmt.Errorf("%w: the version command printed no version", agent.ErrMissing)
	}
	cmp, err := integration.CompareVersions(version, minVersion)
	if err != nil {
		return agent.Installation{}, fmt.Errorf("claudecode: reading the version: %w", err)
	}
	if cmp < 0 {
		return agent.Installation{Path: path, Version: version}, fmt.Errorf("%w: found %s, need %s or newer", agent.ErrTooOld, version, minVersion)
	}

	found = agent.Installation{Path: path, Version: version}
	a.cache.mu.Lock()
	a.cache.found, a.cache.until = found, a.opts.Clock.Now().Add(detectTTL)
	a.cache.mu.Unlock()
	return found, nil
}

// AuthStatus reads the sign-in state from the agent's status command, run under the
// member's environment. Exit 0 is signed in and 1 is not; anything else is an error that
// carries the exit code only, because the output names the account.
func (a *Adapter) AuthStatus(ctx context.Context, memberEnv agent.Env) (agent.AuthState, error) {
	path, ok := a.find()
	if !ok {
		return agent.AuthState{}, agent.ErrMissing
	}
	r, err := a.run(ctx, memberEnv, path, "auth", "status")
	if err != nil {
		return agent.AuthState{}, err
	}
	switch {
	case r.startErr != nil:
		return agent.AuthState{}, errors.New("claudecode: the status command could not be started")
	case r.timedOut:
		return agent.AuthState{}, fmt.Errorf("claudecode: the status command timed out after %s", commandTimeout)
	case r.exit == 1:
		return agent.AuthState{}, nil
	case r.exit != 0:
		return agent.AuthState{}, fmt.Errorf("claudecode: the status command exited with code %d", r.exit)
	}

	// Output that is not a JSON object leaves keys nil, so every label stays empty.
	var keys map[string]json.RawMessage
	if json.Unmarshal(r.out, &keys) != nil {
		keys = nil
	}
	text := func(key string) string {
		var s string
		if json.Unmarshal(keys[key], &s) != nil {
			return ""
		}
		return s
	}
	return agent.AuthState{
		SignedIn:  true,
		Method:    text("authMethod"),
		Identity:  text("email"),
		ExpiresAt: expiry(text("loginExpiresAt")),
	}, nil
}

// expiry reads an RFC 3339 time or a date (midnight UTC). Anything else is no expiry.
func expiry(s string) time.Time {
	for _, layout := range []string{time.RFC3339, time.DateOnly} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// LoginCommand is the interactive sign-in to run in a PTY. It names the program by the path
// found, which may be outside PATH; when none is found, starting the command fails.
func (a *Adapter) LoginCommand(memberEnv agent.Env) agent.Command {
	path, ok := a.find()
	if !ok {
		path = program
	}
	return agent.Command{Argv: []string{path, "auth", "login"}, Env: slices.Clone(memberEnv)}
}

// find looks the program up on PATH and then in the folder Anthropic's installer uses, under
// the user's home on every system. exec.LookPath adds the Windows file extensions.
func (a *Adapter) find() (string, bool) {
	if path, err := exec.LookPath(program); err == nil {
		return path, true
	}
	home := a.opts.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if !filepath.IsAbs(home) {
		return "", false
	}
	path, err := exec.LookPath(filepath.Join(home, ".local", "bin", program))
	return path, err == nil
}

// ran is what one command run left behind.
type ran struct {
	out      []byte // standard output, at most maxOutput bytes
	exit     int
	timedOut bool
	startErr error
}

// run runs path with the daemon's environment (without the brand-prefixed variables) plus
// env, and kills it after commandTimeout or when ctx ends. Standard error is discarded. The
// error is only the context's: a command that fails or cannot start is a result.
func (a *Adapter) run(ctx context.Context, env agent.Env, path string, args ...string) (ran, error) {
	if err := ctx.Err(); err != nil {
		return ran{}, err
	}
	cmd := exec.Command(path, args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, brand.EnvPrefix) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, env...) // the last entry of a name wins
	out := &capBuf{}
	cmd.Stdout = out
	cmd.WaitDelay = pipeWait
	if err := cmd.Start(); err != nil {
		return ran{startErr: err}, nil
	}
	timer := a.opts.Clock.NewTimer(commandTimeout)
	defer timer.Stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait() // the exit code is read from ProcessState
	}()
	var r ran
	select {
	case <-done:
	case <-timer.C():
		_ = cmd.Process.Kill()
		<-done
		r.timedOut = true
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-done
		return ran{}, ctx.Err()
	}
	r.out, r.exit = out.b.Bytes(), -1
	if cmd.ProcessState != nil {
		r.exit = cmd.ProcessState.ExitCode()
	}
	return r, nil
}

// capBuf keeps the first maxOutput bytes written to it and drops the rest, so a chatty
// program can neither fill memory nor block on a full pipe.
type capBuf struct{ b bytes.Buffer }

func (c *capBuf) Write(p []byte) (int, error) {
	if room := maxOutput - c.b.Len(); room > 0 {
		c.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
