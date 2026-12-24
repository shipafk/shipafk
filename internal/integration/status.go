package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
)

const (
	// StatusTimeout is how long a status command may run before its process tree is killed.
	StatusTimeout = 10 * time.Second
	// DetailMax is the longest stored detail, in bytes.
	DetailMax = 1024

	maxCapture   = 64 << 10        // output kept from a command; the rest is read and dropped
	minSecretLen = 6               // shorter env values are not treated as secrets
	pipeWait     = 2 * time.Second // how long a finished command's output pipes may stay open
	redacted     = "[redacted]"
)

// StatusResult is the outcome of one status command run.
type StatusResult struct {
	OK       bool   // the exit code is ok_exit and, when there is an identity_regex, the output matches it
	TimedOut bool   // the tree was killed after StatusTimeout
	Identity string // first group of identity_regex, "" if none
	Detail   string // the tool's message: scrubbed first, then capped at DetailMax bytes
}

// RunStatus runs the status command with env ("K=V" entries) added to the daemon's
// environment. The timeout is armed on clk. A failing tool is a result, not an error.
func RunStatus(ctx context.Context, clk clock.Clock, s Status, env []string) (StatusResult, error) {
	if len(s.Command) == 0 {
		return StatusResult{}, errors.New("integration: the manifest has no status command")
	}
	var idRe *regexp.Regexp
	if s.IdentityRegex != "" {
		var err error
		if idRe, err = regexp.Compile(s.IdentityRegex); err != nil {
			return StatusResult{}, fmt.Errorf("integration: identity_regex: %w", err)
		}
	}
	r, err := runTool(ctx, clk, s.Command, env)
	if err != nil {
		return StatusResult{}, err
	}
	switch {
	case r.startErr != nil:
		return StatusResult{Detail: scrub(r.startErr.Error(), env)}, nil
	case r.timedOut:
		return StatusResult{TimedOut: true, Detail: fmt.Sprintf("the status command timed out after %s", StatusTimeout)}, nil
	case r.exit == s.OKExit && (idRe == nil || idRe.MatchString(r.out)):
		return StatusResult{OK: true, Identity: capUTF8(redactValues(firstGroup(idRe, r.out), env), DetailMax)}, nil
	}
	detail := scrub(r.out, env)
	switch {
	case detail != "":
	case r.exit == s.OKExit:
		detail = "the status command did not report a signed-in account"
	default:
		detail = fmt.Sprintf("the status command exited with code %d", r.exit)
	}
	return StatusResult{Detail: detail}, nil
}

// Checker refreshes and stores the state of an integration.
type Checker struct {
	st  *Store
	clk clock.Clock
	// offline reports a failure that says nothing about the sign-in; nil means every failure
	// counts.
	offline func(StatusResult) bool
}

// NewChecker returns a Checker that stores into st and reads time from clk.
func NewChecker(st *Store, clk clock.Clock) *Checker { return &Checker{st: st, clk: clk} }

// Check runs detect (when the manifest has one) and status for (scope, scopeID) and stores
// the new State: missing, installed, connected, or error (only when the row was connected
// or error before). A manifest with no status command keeps a connected or error row as it
// is, because nothing can tell otherwise, and so does a failure that offline reports.
func (c *Checker) Check(ctx context.Context, m Manifest, scope Scope, scopeID string, env []string) (State, error) {
	prior, had, err := c.st.Get(ctx, m.ID, scope, scopeID)
	if err != nil {
		return State{}, err
	}
	next := State{IntegrationID: m.ID, Scope: scope, ScopeID: scopeID}
	if len(m.Detect.Command) > 0 {
		var det Detected
		m, det, err = detectTool(ctx, m)
		if err != nil {
			return State{}, err
		}
		if det.Status == StatusMissing {
			next.Status = StatusMissing
			return c.save(ctx, prior, next)
		}
		next.InstalledVer = det.Version
	}
	wasConnected := had && (prior.Status == StatusConnected || prior.Status == StatusError)
	if len(m.Auth.Status.Command) == 0 {
		next.Status = StatusInstalled
		if wasConnected {
			next.Status, next.Identity = prior.Status, prior.Identity
			_, next.Detail = splitNotice(prior.Detail)
		}
		return c.save(ctx, prior, next)
	}
	res, err := RunStatus(ctx, c.clk, m.Auth.Status, env)
	if err != nil {
		return State{}, err
	}
	switch {
	case res.OK:
		next.Status, next.Identity = StatusConnected, res.Identity
	case wasConnected && c.offline != nil && c.offline(res):
		next.Status, next.Identity = prior.Status, prior.Identity
		_, next.Detail = splitNotice(prior.Detail)
	case wasConnected:
		next.Status, next.Detail = StatusError, res.Detail
	default:
		next.Status, next.Detail = StatusInstalled, res.Detail
	}
	return c.save(ctx, prior, next)
}

// save stores next, carrying the notice line of the earlier row over in every state.
func (c *Checker) save(ctx context.Context, prior, next State) (State, error) {
	date, _ := splitNotice(prior.Detail)
	next.Detail = joinNotice(date, next.Detail)
	return c.st.put(ctx, next)
}

// setDetail replaces the detail of a stored row and nothing else: checked_at stays, because
// no check ran.
func (s *Store) setDetail(ctx context.Context, st State, detail string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE integration_state SET detail = ?
		WHERE integration_id = ? AND scope = ? AND scope_id = ?`,
		nullable(capUTF8(detail, DetailMax)), st.IntegrationID, string(st.Scope), st.ScopeID)
	if err != nil {
		return fmt.Errorf("integration: storing state: %w", err)
	}
	return nil
}

// noticePrefix starts the first line of a detail that records the date a notice was sent
// for. The line is the daemon's own note: it never reaches a client. The control character
// keeps a tool's message from being read as one.
const noticePrefix = "\x1enotice-sent:"

// splitNotice separates the notice line of a detail from the tool's message.
func splitNotice(detail string) (date, message string) {
	line, ok := strings.CutPrefix(detail, noticePrefix)
	if !ok {
		return "", detail
	}
	date, message, _ = strings.Cut(line, "\n")
	return date, message
}

// joinNotice is the reverse of splitNotice; with no date the message stays as it is.
func joinNotice(date, message string) string {
	switch {
	case date == "":
		return message
	case message == "":
		return noticePrefix + date
	}
	return noticePrefix + date + "\n" + message
}

// detectTool runs detection for m and returns the manifest to use with the result. When the
// main tool is not found, or its version cannot be read, the first alternative that reports a
// version replaces the detect and status commands in the returned copy.
func detectTool(ctx context.Context, m Manifest) (Manifest, Detected, error) {
	main, err := RunDetect(ctx, m.Detect)
	if err != nil || len(m.Alternatives) == 0 {
		return m, main, err
	}
	if main.Status == StatusInstalled && (main.Version != "" || m.Detect.VersionRegex == "") {
		return m, main, nil
	}
	for _, a := range m.Alternatives {
		det, err := RunDetect(ctx, a.Detect)
		if err != nil {
			return m, Detected{}, err
		}
		if det.Status == StatusInstalled && det.Version != "" {
			m.Detect, m.Auth.Status = a.Detect, a.Status
			return m, det, nil
		}
	}
	return m, main, nil
}

// ran is what one command run left behind.
type ran struct {
	out      string // stdout and stderr together, at most maxCapture bytes
	exit     int
	timedOut bool
	startErr error // the command could not be started (for example not on PATH)
}

// runTool runs argv with the daemon's environment (without the brand-prefixed variables)
// plus env, and kills the whole process tree when StatusTimeout passes on clk. The error is
// only the context's: a command that fails or cannot start is a result.
func runTool(ctx context.Context, clk clock.Clock, argv, env []string) (ran, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, brand.EnvPrefix) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, env...) // the last entry of a name wins
	out := &capBuf{}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = pipeWait
	tr, err := startTree(cmd)
	if err != nil {
		return ran{startErr: err}, nil
	}
	defer tr.close()
	timer := clk.NewTimer(StatusTimeout)
	defer timer.Stop()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	r := ran{}
	select {
	case <-done:
	case <-timer.C():
		tr.kill()
		<-done
		r.timedOut = true
	case <-ctx.Done():
		tr.kill()
		<-done
		return ran{}, ctx.Err()
	}
	r.out, r.exit = out.String(), -1
	if cmd.ProcessState != nil {
		r.exit = cmd.ProcessState.ExitCode()
	}
	return r, nil
}

// capBuf keeps the first maxCapture bytes written to it and drops the rest, so a chatty
// tool can neither fill memory nor block on a full pipe.
type capBuf struct{ b bytes.Buffer }

func (c *capBuf) Write(p []byte) (int, error) {
	if room := maxCapture - c.b.Len(); room > 0 {
		c.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (c *capBuf) String() string { return c.b.String() }

// firstGroup returns group 1 of the first match of re (the whole match when re has no
// group), or "" for no match or a nil re.
func firstGroup(re *regexp.Regexp, s string) string {
	if re == nil {
		return ""
	}
	m := re.FindStringSubmatch(s)
	switch {
	case m == nil:
		return ""
	case len(m) > 1:
		return m[1]
	}
	return m[0]
}

var (
	// secretName matches the names of environment variables that hold secrets.
	secretName = regexp.MustCompile(`(?i)TOKEN|SECRET|PASS|KEY|CREDENTIAL|AUTH|PRIVATE|COOKIE`)
	// tokenShaped matches well-known token formats and, last, any 40 or more characters of
	// a token alphabet.
	tokenShaped = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}|(?i:bearer\s+)[A-Za-z0-9._~+/=-]{8,}|[A-Za-z0-9_-]{40,}`)
)

// scrub makes a tool message safe to store: valid UTF-8, the values of the secret-looking
// variables of env and token-shaped strings replaced, and only then cut to DetailMax, so no
// part of a secret that straddles the cut survives.
func scrub(s string, env []string) string {
	s = tokenShaped.ReplaceAllString(redactValues(s, env), redacted)
	return capUTF8(strings.TrimSpace(s), DetailMax)
}

// redactValues replaces the values of the secret-looking variables of env in s.
// ponytail: only the raw form of a value is matched, not an encoded one.
func redactValues(s string, env []string) string {
	s = strings.ToValidUTF8(s, "")
	var vals []string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && len(v) >= minSecretLen && secretName.MatchString(k) {
			vals = append(vals, v)
		}
	}
	// Longest first, so a value that contains another is replaced whole.
	slices.SortFunc(vals, func(a, b string) int { return len(b) - len(a) })
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, redacted)
	}
	return s
}
