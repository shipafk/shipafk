// Every call of the GitHub command line goes through this file.
package github

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	ghTimeout  = 30 * time.Second
	ghMaxOut   = 4 << 20
	ghMaxErr   = 64 << 10        // standard error is only read to name the failure
	ghPipeWait = 2 * time.Second // how long a finished command's pipes may stay open
	ghMaxWords = 1000            // characters of GitHub's own words in an error
	shareFor   = 3 * time.Second // how long the answer of a read is shared
)

func ghError(code, message string) *rpc.Error {
	return &rpc.Error{Code: -32000, DataCode: code, Message: message}
}

var (
	errNotConnected = ghError("integration_missing", "GitHub is not connected for you on this server. Connect it on the GitHub screen under Integrations.")
	errSignedOut    = ghError("integration_missing", "GitHub did not accept your sign-in. Connect again on the GitHub screen under Integrations.")
	errNoCLI        = ghError("integration_missing", "The GitHub command line (gh) is not installed on the server. Install it from the GitHub screen under Integrations.")
	errNotOnGitHub  = ghError("failed_precondition", "This project is not on GitHub.")
	errNotFound     = ghError("not_found", "GitHub did not find it, or your account cannot see it.")
	errUnreachable  = ghError("unavailable", "The server could not reach GitHub. Try again.")
	errSlow         = ghError("unavailable", "GitHub did not answer in time. Try again.")
	errNotStarted   = ghError("unavailable", "The GitHub command line could not be started on the server.")
	errTooMuch      = ghError("resource_exhausted", "GitHub's answer is too large to read.")
)

// run runs the GitHub command line in dir as the member memberID and returns what it
// printed. dir is the main checkout of a project or the folder of one of its sessions; the
// repository is taken from that project's remote URL.
func (s *Service) run(ctx context.Context, memberID, dir string, args ...string) ([]byte, error) {
	return s.runInput(ctx, memberID, dir, nil, args...)
}

// runInput is run with stdin on standard input, for arguments such as "--body-file -". A nil
// stdin sends nothing. A call with stdin is never shared.
func (s *Service) runInput(ctx context.Context, memberID, dir string, stdin []byte, args ...string) ([]byte, error) {
	env, err := s.memberEnv(ctx, memberID)
	if err != nil {
		return nil, err
	}
	remote, err := s.remoteURL(ctx, dir)
	if err != nil {
		return nil, err
	}
	repo, err := repoSlug(remote)
	if err != nil {
		return nil, err
	}
	argv := slices.Clone(args)
	switch {
	case len(args) > 0 && args[0] == "api":
		env["GH_REPO"] = repo // gh api has no --repo; it fills {owner} and {repo} from this
	case len(args) > 1 && args[0] == "repo" && args[1] == "view":
		argv = slices.Insert(argv, 2, repo) // gh repo view takes the repository as an argument
	default:
		argv = append(argv, "--repo", repo)
	}
	call := func(ctx context.Context) ([]byte, error) { return s.gh(ctx, env, dir, stdin, argv) }
	if stdin != nil || !isRead(args) {
		// Nothing read before or during a change may be handed out after it.
		s.forgetReads()
		defer s.forgetReads()
		return call(ctx)
	}
	return s.shared(ctx, readKey{s: s, member: memberID, dir: dir, args: fmt.Sprintf("%q", argv)}, call)
}

// Connected returns nil when the member has connected GitHub, and otherwise why not.
func (s *Service) Connected(ctx context.Context, memberID string) error {
	_, err := s.memberEnv(ctx, memberID)
	return err
}

// api calls one endpoint of GitHub's API as the member memberID.
func (s *Service) api(ctx context.Context, memberID, dir, endpoint string, args ...string) ([]byte, error) {
	return s.run(ctx, memberID, dir, append([]string{"api", endpoint}, args...)...)
}

// memberEnv is a copy of the member's GitHub environment. Without a configuration folder of
// their own gh would use the sign-in of the daemon's user, so that counts as not connected.
func (s *Service) memberEnv(ctx context.Context, memberID string) (map[string]string, error) {
	env, err := s.cfg.Env(ctx, memberID)
	if err != nil {
		return nil, fmt.Errorf("github: the member's environment: %w", err)
	}
	if env["GH_CONFIG_DIR"] == "" {
		return nil, errNotConnected
	}
	return maps.Clone(env), nil
}

// remoteURL reads the remote URL of the project whose main checkout, or one of whose session
// folders, is dir. It comes from the server's records, not from the repository's own
// configuration, which anything working in the folder can change.
func (s *Service) remoteURL(ctx context.Context, dir string) (string, error) {
	if s.cfg.DB == nil {
		return "", errors.New("github: no database")
	}
	var remote string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT COALESCE(remote_url, '') FROM projects
		WHERE path = ?1 OR id IN (SELECT project_id FROM sessions WHERE workdir = ?1)
		ORDER BY path = ?1 DESC LIMIT 1`, dir).Scan(&remote)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("github: no project has this folder")
	}
	if err != nil {
		return "", fmt.Errorf("github: the project's remote: %w", err)
	}
	return remote, nil
}

var (
	scpRemote = regexp.MustCompile(`^(?:[^@/:]+@)?([^@/:]+):(.+)$`)
	ownerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.][A-Za-z0-9_.-]{0,99}$`)
)

// repoSlug returns the owner/name of a remote URL on github.com.
func repoSlug(remote string) (string, error) {
	var host, path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return "", errNotOnGitHub
		}
		switch u.Scheme {
		case "https", "http", "ssh", "git":
			host, path = u.Hostname(), u.Path
		}
	} else if m := scpRemote.FindStringSubmatch(remote); m != nil {
		host, path = m[1], m[2]
	}
	// ssh.github.com is GitHub's address for SSH over port 443.
	if !strings.EqualFold(host, "github.com") && !strings.EqualFold(host, "ssh.github.com") {
		return "", errNotOnGitHub
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if !ownerName.MatchString(path) || strings.HasSuffix(path, "/.") || strings.HasSuffix(path, "/..") {
		return "", errNotOnGitHub
	}
	return path, nil
}

// isRead reports whether args only read, so that their answer may be shared.
func isRead(args []string) bool {
	if len(args) < 2 {
		return false
	}
	switch args[0] {
	case "pr":
		return slices.Contains([]string{"list", "view", "checks", "diff"}, args[1])
	case "run":
		return args[1] == "list" || args[1] == "view"
	case "repo":
		return args[1] == "view"
	case "api":
		if args[1] == "graphql" {
			return false
		}
		return !slices.ContainsFunc(args[2:], func(a string) bool {
			return slices.ContainsFunc([]string{"-X", "-f", "-F", "--method", "--field", "--raw-field", "--input"},
				func(p string) bool { return strings.HasPrefix(a, p) })
		})
	}
	return false
}

type readKey struct {
	s                 *Service
	member, dir, args string
}

// sharedRead is one read in flight, or just answered. Its fields are guarded by reads.
type sharedRead struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	finished bool
	expires  time.Time
	out      []byte
	err      error
}

var reads = struct {
	sync.Mutex
	m map[readKey]*sharedRead
}{m: map[readKey]*sharedRead{}}

// shared runs call once for all callers with the same key, and hands its answer to those who
// ask within shareFor after it. A failure is not kept. The call ends when its last caller
// gives up, and that caller waits for it.
func (s *Service) shared(ctx context.Context, key readKey, call func(context.Context) ([]byte, error)) ([]byte, error) {
	reads.Lock()
	for k, r := range reads.m {
		if r.finished && !k.s.cfg.Clock.Now().Before(r.expires) {
			delete(reads.m, k)
		}
	}
	r := reads.m[key]
	if r == nil {
		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		r = &sharedRead{done: make(chan struct{}), cancel: cancel}
		reads.m[key] = r
		go func() {
			defer close(r.done)
			defer cancel()
			out, err := call(callCtx)
			reads.Lock()
			defer reads.Unlock()
			r.out, r.err, r.finished = out, err, true
			r.expires = s.cfg.Clock.Now().Add(shareFor)
			if err != nil && reads.m[key] == r {
				delete(reads.m, key)
			}
		}()
	}
	r.waiters++
	reads.Unlock()

	select {
	case <-r.done:
		return bytes.Clone(r.out), r.err
	case <-ctx.Done():
	}
	reads.Lock()
	r.waiters--
	last := r.waiters == 0 && !r.finished
	if last {
		r.cancel()
		if reads.m[key] == r {
			delete(reads.m, key)
		}
	}
	reads.Unlock()
	if last {
		<-r.done
	}
	return nil, ctx.Err()
}

func (s *Service) forgetReads() {
	reads.Lock()
	defer reads.Unlock()
	maps.DeleteFunc(reads.m, func(k readKey, _ *sharedRead) bool { return k.s == s })
}

// gh runs the command once and turns its failure into the error a member reads.
func (s *Service) gh(ctx context.Context, env map[string]string, dir string, stdin []byte, argv []string) ([]byte, error) {
	out, stderr, exit, err := s.execGh(ctx, env, dir, stdin, argv)
	if err != nil {
		return nil, err
	}
	if exit != 0 {
		return nil, s.failure(ctx, env, dir, exit, stderr, out)
	}
	return out, nil
}

// execGh starts gh with a list of arguments, never a shell, and stops its whole process tree
// after ghTimeout or when ctx ends.
func (s *Service) execGh(ctx context.Context, env map[string]string, dir string, stdin []byte, argv []string) (out []byte, stderr string, exit int, err error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return nil, "", 0, errNoCLI
	}
	cmd := exec.Command(path, argv...)
	cmd.Dir, cmd.Env = dir, ghEnv(env)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stdout, errOut := &limitBuffer{max: ghMaxOut}, &limitBuffer{max: ghMaxErr}
	cmd.Stdout, cmd.Stderr = stdout, errOut
	cmd.WaitDelay = ghPipeWait
	tree, err := startTree(cmd)
	if err != nil {
		return nil, "", 0, errNotStarted
	}
	defer tree.close()
	timer := s.cfg.Clock.NewTimer(ghTimeout)
	defer timer.Stop()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
		if errors.Is(err, exec.ErrWaitDelay) {
			tree.kill() // something it started still holds the pipes
		}
	case <-timer.C():
		tree.kill()
		<-done
		return nil, "", 0, errSlow
	case <-ctx.Done():
		tree.kill()
		<-done
		return nil, "", 0, ctx.Err()
	}
	if cmd.ProcessState == nil {
		return nil, "", 0, errNotStarted
	}
	if stdout.cut {
		return nil, "", 0, errTooMuch
	}
	return stdout.b.Bytes(), errOut.b.String(), cmd.ProcessState.ExitCode(), nil
}

// ghEnv is the daemon's environment without the brand's variables and every GH_ and GITHUB_
// one (a token of the daemon's user must never answer for a member), plus the member's.
func ghEnv(member map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name := strings.ToUpper(kv) // names are not case-sensitive on Windows
		if !strings.HasPrefix(name, "GH_") && !strings.HasPrefix(name, "GITHUB_") && !strings.HasPrefix(kv, brand.EnvPrefix) {
			env = append(env, kv)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(member)) {
		env = append(env, k+"="+member[k])
	}
	return append(env, "GH_PROMPT_DISABLED=1", "NO_COLOR=1", "GH_NO_UPDATE_NOTIFIER=1") // the last entry of a name wins
}

// limitBuffer keeps the first max bytes, drops the rest and records that it did. It does not
// embed the buffer: io.Copy would then fill it through ReadFrom, past the limit.
type limitBuffer struct {
	b   bytes.Buffer
	max int
	cut bool
}

func (l *limitBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := l.max - l.b.Len(); n > room {
		l.cut = true
		p = p[:max(room, 0)]
	}
	l.b.Write(p)
	return n, nil
}

var (
	tokenShaped = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9_]+|github_pat_[A-Za-z0-9_]+`)
	httpStatus  = regexp.MustCompile(`\bHTTP (\d{3})\b`)
	rateLimited = regexp.MustCompile(`(?i)rate limit (already )?exceeded|secondary rate limit|\bHTTP 429\b`)
	signedOut   = regexp.MustCompile(`(?i)gh auth login|bad credentials|authentication required`)
	unresolved  = regexp.MustCompile(`(?i)could not resolve to an? `)
	noNetwork   = regexp.MustCompile(`(?i)error connecting to|dial tcp|no such host|connection refused|connection reset|network is unreachable|i/o timeout|TLS handshake|tls: |proxyconnect|unexpected EOF|Client\.Timeout`)
)

// failure names what went wrong from gh's standard error and exit code, and from answer,
// GitHub's own, which has the reasons of a refusal.
func (s *Service) failure(ctx context.Context, env map[string]string, dir string, exit int, stderr string, answer []byte) error {
	msg := clean(stderr)
	status := ""
	if m := httpStatus.FindStringSubmatch(msg); m != nil {
		status = m[1]
	}
	switch {
	case rateLimited.MatchString(msg):
		return s.rateLimit(ctx, env, dir)
	case status == "401", status == "" && (exit == 4 || signedOut.MatchString(msg)):
		return errSignedOut
	case status == "404", status == "" && unresolved.MatchString(msg):
		return errNotFound
	case status == "403", status == "422":
		if why := reasons(answer); why != "" {
			msg = why
		}
		return refused(msg)
	case strings.HasPrefix(status, "5"), status == "" && noNetwork.MatchString(msg):
		return errUnreachable
	}
	return refused(msg) // such as a refused merge, which names no status
}

// clean makes gh's words safe to show: valid UTF-8 without anything shaped like a token.
func clean(s string) string {
	s = tokenShaped.ReplaceAllString(strings.ToValidUTF8(s, ""), "[redacted]")
	s = strings.TrimPrefix(strings.TrimSpace(s), "gh: ")
	if m := wrapped.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return s
}

// wrapped is a refusal inside gh's own words about the call that it made.
var wrapped = regexp.MustCompile(`^(?:failed to [a-z ]+: )?GraphQL: (.+) \([A-Za-z]+\)$`)

// reasons joins the errors of an answer of GitHub's API. Its message alone is often only the
// name of the status.
func reasons(answer []byte) string {
	var a struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(answer, &a) != nil {
		return ""
	}
	var why []string
	for _, raw := range a.Errors {
		var words string
		if json.Unmarshal(raw, &words) != nil {
			var e struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(raw, &e)
			words = e.Message
		}
		if words = clean(words); words != "" && !slices.Contains(why, words) {
			why = append(why, strings.TrimSuffix(words, ".")+".")
		}
	}
	return strings.Join(why, " ")
}

// refused passes GitHub's own words on, cut after they were cleaned.
func refused(words string) error {
	if words == "" {
		words = "GitHub refused the request."
	}
	if r := []rune(words); len(r) > ghMaxWords {
		words = string(r[:ghMaxWords])
	}
	return ghError("failed_precondition", words)
}

// rateLimit asks GitHub when the used-up limit resets; that call does not count against it.
func (s *Service) rateLimit(ctx context.Context, env map[string]string, dir string) error {
	var limits struct {
		Resources map[string]struct {
			Remaining int   `json:"remaining"`
			Reset     int64 `json:"reset"`
		} `json:"resources"`
	}
	var reset int64
	out, _, exit, err := s.execGh(ctx, env, dir, nil, []string{"api", "rate_limit"})
	if err == nil && exit == 0 && json.Unmarshal(out, &limits) == nil {
		for _, l := range limits.Resources {
			if l.Remaining == 0 {
				reset = max(reset, l.Reset)
			}
		}
	}
	if reset == 0 { // a secondary limit names no time
		return ghError("resource_exhausted", "GitHub's rate limit is used up. Try again in a few minutes.")
	}
	return ghError("resource_exhausted", "GitHub's rate limit is used up. It resets at "+
		time.Unix(reset, 0).UTC().Format("2006-01-02 15:04 UTC")+".")
}
