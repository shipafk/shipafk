// Package git runs the system git binary for the project features (F-10, later F-18):
// explicit argument lists (never a shell), a sanitized environment, a process group killed
// on cancel, bounded output and errors that never carry credentials. It never uses a git
// library: the daemon runs the real git, version 2.40 or newer.
//
// The runner takes working directories that the caller already confined (internal/fs/confine)
// and refuses relative or missing ones. Text that came from a user reaches git only as a
// URL (ValidateURL), a folder name or a branch name, each checked here and placed after
// `--` or behind a flag that takes it as a value.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Defaults used when an Options field is zero.
const (
	DefaultTimeout   = 10 * time.Minute
	DefaultMaxStdout = 1 << 20
	DefaultMaxStderr = 64 << 10
)

// Sentinel errors; callers match them with errors.Is.
var (
	ErrInvalidDir      = errors.New("git: working directory is not an absolute existing directory")
	ErrInvalidURL      = errors.New("git: URL refused")
	ErrInvalidArgument = errors.New("git: argument refused")
	ErrEnvNotAllowed   = errors.New("git: environment variable not allowed")
	ErrGitNotFound     = errors.New("git: git binary not found")
	ErrGitTooOld       = errors.New("git: git is older than the required version")
	ErrTimeout         = errors.New("git: command timed out")
	ErrNoHead          = errors.New("git: the remote has no HEAD")
)

// Error is a git command that exited non-zero. Error() is "<cause>: <first stderr line>"
// with credentials stripped.
type Error struct {
	Cause    Cause
	ExitCode int
	line     string
}

func (e *Error) Error() string {
	if e.line == "" {
		return fmt.Sprintf("%s: git exited with status %d", e.Cause, e.ExitCode)
	}
	return string(e.Cause) + ": " + e.line
}

// ConfigPair is one per-process configuration entry, delivered through GIT_CONFIG_COUNT.
type ConfigPair struct{ Key, Value string }

// Options configures a Runner.
type Options struct {
	Timeout           time.Duration     // per command; DefaultTimeout when zero
	MaxStdout         int               // bytes kept; DefaultMaxStdout when zero
	MaxStderr         int               // bytes kept; DefaultMaxStderr when zero
	AllowFileProtocol bool              // protocol.file.allow=always and local clone sources, bypassing the URL scheme check; tests only, never set for a user-supplied URL
	Env               map[string]string // extra child environment, allow-listed names only
	Config            []ConfigPair      // extra per-process config, after the runner's own
	Logger            *slog.Logger

	// CredentialEnv is the trusted credential environment of every command of this runner,
	// built from an integration manifest under the callEnv rules, never from RPC params or
	// a URL, and never logged.
	CredentialEnv map[string]string
}

// Runner runs git. It is safe for concurrent use.
type Runner struct {
	opts Options
	log  *slog.Logger
	cred perCall // Options.CredentialEnv, checked

	mu     sync.Mutex
	okPath string // the git binary that passed the version check
	okVer  Version
}

var (
	// callerEnvRe is the whole allow-list of caller variables: the askpass program and the
	// values it reads. Anything else (PATH, GIT_*, LC_*, PAGER, ...) belongs to the runner.
	callerEnvRe = regexp.MustCompile(`^(?:GIT_ASKPASS|SSH_ASKPASS|ASKPASS_[A-Z0-9_]+)$`)
	configKeyRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*(?:\.[^\s=]+)?\.[A-Za-z][A-Za-z0-9-]*$`)
	subRe       = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	branchRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,199}$`)
	nameRe      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,254}$`)
)

// New validates opts and returns a Runner. It does not start git.
func New(opts Options) (*Runner, error) {
	if opts.Timeout < 0 || opts.MaxStdout < 0 || opts.MaxStderr < 0 {
		return nil, errors.New("git: negative limit in options")
	}
	if opts.Timeout == 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.MaxStdout == 0 {
		opts.MaxStdout = DefaultMaxStdout
	}
	if opts.MaxStderr == 0 {
		opts.MaxStderr = DefaultMaxStderr
	}
	for k, v := range opts.Env {
		if !callerEnvRe.MatchString(k) || strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("%w: %q", ErrEnvNotAllowed, k)
		}
	}
	for _, p := range opts.Config {
		if !configOK(p) {
			return nil, fmt.Errorf("git: configuration key %q is not allowed", p.Key)
		}
	}
	cred, err := callEnv(opts.CredentialEnv)
	if err != nil {
		return nil, err
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Runner{opts: opts, log: log, cred: cred}, nil
}

// configOK is the check every per-process configuration entry passes: a well-formed key
// outside protocol.* and a value without NUL.
func configOK(p ConfigPair) bool {
	return configKeyRe.MatchString(p.Key) && !strings.HasPrefix(strings.ToLower(p.Key), "protocol.") &&
		!strings.ContainsRune(p.Value, 0)
}

// perCall is what one call adds to the runner-wide setup: configuration entries after the
// runner's own, environment variables that passed callEnv, and the author and standard
// input of a Cmd.
type perCall struct {
	config []ConfigPair
	env    map[string]string
	author *Signature
	stdin  []byte
}

// maxCallConfig bounds the GIT_CONFIG_COUNT of a per-call environment.
const maxCallConfig = 8

// credentialHelpers are the only non-empty credential helper values a per-call environment
// may set: the helper the bundled github manifest declares (integrations/github/integration.json).
var credentialHelpers = []string{"!gh auth git-credential"}

var callConfigRe = regexp.MustCompile(`^GIT_CONFIG_(?:KEY|VALUE)_([0-9])$`)

// credentialKey admits credential.helper and credential.https://<host>.helper, never a key
// that names a command, a program or an exec on its own.
func credentialKey(k string) bool {
	l := strings.ToLower(k)
	if strings.Contains(l, "command") || strings.Contains(l, "program") || strings.Contains(l, "exec") {
		return false
	}
	return l == "credential.helper" || strings.HasPrefix(l, "credential.https://") && strings.HasSuffix(l, ".helper")
}

// callEnv checks the trusted per-process environment a caller builds from an integration
// manifest (never from RPC params or a URL): GH_CONFIG_DIR, an absolute path, and at most
// maxCallConfig GIT_CONFIG_KEY_<n>/GIT_CONFIG_VALUE_<n> pairs below GIT_CONFIG_COUNT, each
// a credential helper key whose value is empty (a reset) or one of credentialHelpers. The
// pairs are returned as configuration entries so that they follow the runner's own; the
// refusal names the variable, never its value.
func callEnv(env map[string]string) (perCall, error) {
	var x perCall
	if len(env) == 0 {
		return x, nil
	}
	refuse := func(k string) (perCall, error) { return perCall{}, fmt.Errorf("%w: %q", ErrEnvNotAllowed, k) }
	count := 0
	if c, ok := env["GIT_CONFIG_COUNT"]; ok {
		n, err := strconv.Atoi(c)
		if err != nil || n < 0 || n > maxCallConfig || strconv.Itoa(n) != c {
			return refuse("GIT_CONFIG_COUNT")
		}
		count = n
	}
	x.config = make([]ConfigPair, count)
	keys, vals := make([]bool, count), make([]bool, count)
	for _, k := range slices.Sorted(maps.Keys(env)) {
		v := env[k]
		if strings.ContainsRune(v, 0) {
			return refuse(k)
		}
		switch m := callConfigRe.FindStringSubmatch(k); {
		case k == "GIT_CONFIG_COUNT":
		case k == "GH_CONFIG_DIR":
			if !filepath.IsAbs(v) {
				return refuse(k)
			}
			x.env = map[string]string{k: v}
		case m == nil || int(m[1][0]-'0') >= count:
			return refuse(k)
		case strings.HasPrefix(k, "GIT_CONFIG_KEY_"):
			n := int(m[1][0] - '0')
			x.config[n].Key, keys[n] = v, true
		default:
			n := int(m[1][0] - '0')
			x.config[n].Value, vals[n] = v, true
		}
	}
	for i, p := range x.config {
		n := strconv.Itoa(i)
		if !keys[i] || !configOK(p) || !credentialKey(p.Key) {
			return refuse("GIT_CONFIG_KEY_" + n)
		}
		if !vals[i] || p.Value != "" && !slices.Contains(credentialHelpers, p.Value) {
			return refuse("GIT_CONFIG_VALUE_" + n)
		}
	}
	return x, nil
}

// inherited names the variables copied from the daemon's environment: where git and its
// helpers are, who the user is, the ssh agent and the proxy and certificate settings that
// a network clone needs. Everything else, GIT_* above all, is dropped.
var inherited = []string{
	"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "TMP", "TEMP", "SystemRoot", "windir", "ComSpec", "PATHEXT", "USERPROFILE",
	"APPDATA", "LOCALAPPDATA", "SSH_AUTH_SOCK", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy",
}

// askpassNone is an askpass program that prints nothing and fails, so git reports "terminal
// prompts disabled" and nothing waits for a person. A caller's GIT_ASKPASS replaces it.
const askpassNone = "false"

// environ builds the child environment from nothing: the inherited names, the fixed
// hardening, the caller's allow-listed variables and the per-process configuration.
func (r *Runner) environ(x perCall) []string {
	env := map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_ASKPASS":         askpassNone,
		"LC_ALL":              "C",
	}
	for _, k := range inherited {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	for k, v := range r.opts.Env {
		env[k] = v
	}
	for k, v := range r.cred.env {
		env[k] = v
	}
	for k, v := range x.env {
		env[k] = v
	}
	file := "never"
	if r.opts.AllowFileProtocol {
		file = "always"
	}
	pairs := []ConfigPair{
		{"protocol.ext.allow", "never"},
		{"protocol.file.allow", file},
		{"credential.helper", ""}, // resets every helper a lower level could add
		{"core.sshCommand", "ssh -o BatchMode=yes"},
	}
	pairs = append(append(append(pairs, r.cred.config...), x.config...), r.opts.Config...)
	env["GIT_CONFIG_COUNT"] = strconv.Itoa(len(pairs))
	for i, p := range pairs {
		env["GIT_CONFIG_KEY_"+strconv.Itoa(i)] = p.Key
		env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = p.Value
	}
	if a := x.author; a != nil {
		env["GIT_AUTHOR_NAME"], env["GIT_AUTHOR_EMAIL"] = a.Name, a.Email
		env["GIT_COMMITTER_NAME"], env["GIT_COMMITTER_EMAIL"] = a.Name, a.Email
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// Cmd is one git invocation: Sub is the subcommand word alone, Args are its arguments.
// Args are the caller's own flags and values; user text goes through the typed methods.
type Cmd struct {
	Dir      string // absolute, existing, already confined by the caller
	Sub      string
	Args     []string
	ReadOnly bool // prepends --no-optional-locks

	// Author, when set, is both the author and the committer for this one git process (and
	// the programs it starts). It is never logged.
	Author *Signature
	Stdin  []byte // written to git's standard input; none when nil
	// IndexFile, when set, is the absolute path of the index git uses in place of the
	// checkout's own, so that a command can stage files without touching what is staged.
	IndexFile string
	// WorkTree, when set, is the absolute path of the folder git takes the files from in
	// place of the checkout Dir, which still says which repository it is.
	WorkTree string
}

// Signature is the name and email git records in a commit.
type Signature struct{ Name, Email string }

// usable reports whether neither part is blank or holds a NUL.
func (s Signature) usable() bool {
	for _, v := range []string{s.Name, s.Email} {
		if strings.TrimSpace(v) == "" || strings.ContainsRune(v, 0) {
			return false
		}
	}
	return true
}

// Result is the structured outcome of a command.
type Result struct {
	ExitCode        int
	Stdout, Stderr  []byte // Stderr has URL credentials stripped
	StdoutTruncated bool
	StderrTruncated bool
	Duration        time.Duration
}

func checkDir(dir string) error {
	if !filepath.IsAbs(dir) {
		return ErrInvalidDir
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return ErrInvalidDir
	}
	return nil
}

// Run runs one command. A non-zero exit returns the Result and a *Error.
func (r *Runner) Run(ctx context.Context, c Cmd) (Result, error) {
	return r.run(ctx, c, perCall{}, nil)
}

func (r *Runner) run(ctx context.Context, c Cmd, x perCall, onLine func(string)) (Result, error) {
	if err := checkDir(c.Dir); err != nil {
		return Result{}, err
	}
	if !subRe.MatchString(c.Sub) {
		return Result{}, fmt.Errorf("%w: subcommand %q", ErrInvalidArgument, c.Sub)
	}
	if c.Author != nil && !c.Author.usable() {
		return Result{}, fmt.Errorf("%w: author", ErrInvalidArgument)
	}
	if c.IndexFile != "" {
		if !filepath.IsAbs(c.IndexFile) || strings.ContainsRune(c.IndexFile, 0) {
			return Result{}, fmt.Errorf("%w: index file", ErrInvalidArgument)
		}
		x.env = maps.Clone(x.env)
		if x.env == nil {
			x.env = map[string]string{}
		}
		x.env["GIT_INDEX_FILE"] = c.IndexFile
	}
	if c.WorkTree != "" {
		if !filepath.IsAbs(c.WorkTree) || strings.ContainsRune(c.WorkTree, 0) {
			return Result{}, fmt.Errorf("%w: work tree", ErrInvalidArgument)
		}
		x.env = maps.Clone(x.env)
		if x.env == nil {
			x.env = map[string]string{}
		}
		x.env["GIT_WORK_TREE"] = c.WorkTree
	}
	x.author, x.stdin = c.Author, c.Stdin
	path, _, err := r.ready(ctx)
	if err != nil {
		return Result{}, err
	}
	argv := make([]string, 0, len(c.Args)+2)
	if c.ReadOnly {
		argv = append(argv, "--no-optional-locks")
	}
	argv = append(append(argv, c.Sub), c.Args...)
	return r.exec(ctx, path, c.Dir, argv, x, onLine)
}

// ready finds git and checks its version once per binary.
func (r *Runner) ready(ctx context.Context) (string, Version, error) {
	path, err := exec.LookPath("git")
	if err != nil {
		return "", Version{}, fmt.Errorf("%w: %v", ErrGitNotFound, err)
	}
	r.mu.Lock()
	ok, v := r.okPath == path, r.okVer
	r.mu.Unlock()
	if ok {
		return path, v, nil
	}
	res, err := r.exec(ctx, path, os.TempDir(), []string{"--version"}, perCall{}, nil)
	if err != nil {
		return path, Version{}, err
	}
	v, err = ParseVersion(string(res.Stdout))
	if err != nil {
		return path, Version{}, err
	}
	if !v.AtLeast(MinVersion.Major, MinVersion.Minor) {
		return path, v, fmt.Errorf("%w: found %s, need %s", ErrGitTooOld, v, MinVersion)
	}
	r.mu.Lock()
	r.okPath, r.okVer = path, v
	r.mu.Unlock()
	return path, v, nil
}

// Version runs git --version and returns ErrGitTooOld (with the version) below MinVersion.
func (r *Runner) Version(ctx context.Context) (Version, error) {
	_, v, err := r.ready(ctx)
	return v, err
}

// HasLFS reports whether git-lfs is installed (git lfs version succeeds).
func (r *Runner) HasLFS(ctx context.Context) (bool, error) {
	_, err := r.Run(ctx, Cmd{Dir: os.TempDir(), Sub: "lfs", Args: []string{"version"}})
	var ge *Error
	if errors.As(err, &ge) {
		return false, nil
	}
	return err == nil, err
}

// lfsPairs is what `git lfs install` writes to the global configuration, which the runner
// never reads: without it a clone would leave LFS pointer files instead of the content.
var lfsPairs = []ConfigPair{
	{"filter.lfs.clean", "git-lfs clean -- %f"},
	{"filter.lfs.smudge", "git-lfs smudge -- %f"},
	{"filter.lfs.process", "git-lfs filter-process"},
	{"filter.lfs.required", "true"},
}

func (r *Runner) checkURL(u string) error {
	if r.opts.AllowFileProtocol && !hasControl(u) && u != "" &&
		(filepath.IsAbs(u) || len(u) > 7 && strings.EqualFold(u[:7], "file://")) {
		return nil
	}
	return ValidateURL(u)
}

// CloneRequest clones URL into Dir/Name with submodules.
type CloneRequest struct {
	Dir        string // existing confined parent directory (the working directory)
	Name       string // one path component, the new folder
	URL        string
	OnProgress func(Progress) // called from a goroutine of the runner while the clone runs
	// Env is the trusted per-process credential environment of this clone only, built by the
	// caller from an integration manifest, never from RPC params or the URL (callEnv rules).
	Env map[string]string
}

// Clone runs git clone --progress --recurse-submodules -- URL Name in Dir. It does not
// remove a partial folder; the caller that created the folder owns that cleanup. When
// git-lfs is installed its filters are configured for this process only.
func (r *Runner) Clone(ctx context.Context, req CloneRequest) (Result, error) {
	if err := checkDir(req.Dir); err != nil {
		return Result{}, err
	}
	if !nameRe.MatchString(req.Name) {
		return Result{}, fmt.Errorf("%w: folder name", ErrInvalidArgument)
	}
	if err := r.checkURL(req.URL); err != nil {
		return Result{}, err
	}
	x, err := callEnv(req.Env)
	if err != nil {
		return Result{}, err
	}
	if lfs, err := r.HasLFS(ctx); err != nil {
		return Result{}, err
	} else if lfs {
		x.config = append(slices.Clone(lfsPairs), x.config...)
	}
	var onLine func(string)
	if req.OnProgress != nil {
		onLine = func(l string) {
			if p, ok := ParseProgress(l); ok {
				req.OnProgress(p)
			}
		}
	}
	return r.run(ctx, Cmd{Dir: req.Dir, Sub: "clone", Args: []string{"--progress", "--recurse-submodules", "--", req.URL, req.Name}}, x, onLine)
}

// Init runs git init -b branch in dir (no initial commit).
func (r *Runner) Init(ctx context.Context, dir, branch string) error {
	if err := checkDir(dir); err != nil {
		return err
	}
	if !branchRe.MatchString(branch) {
		return fmt.Errorf("%w: branch name", ErrInvalidArgument)
	}
	_, err := r.Run(ctx, Cmd{Dir: dir, Sub: "init", Args: []string{"-b", branch}})
	return err
}

// RevParse runs a read-only rev-parse in dir and returns trimmed stdout. The arguments are
// the caller's own flags and revisions, never user text.
func (r *Runner) RevParse(ctx context.Context, dir string, args ...string) (string, error) {
	res, err := r.Run(ctx, Cmd{Dir: dir, Sub: "rev-parse", Args: args, ReadOnly: true})
	return strings.TrimSpace(string(res.Stdout)), err
}

// SymbolicRef returns the short branch name HEAD points to in dir.
func (r *Runner) SymbolicRef(ctx context.Context, dir string) (string, error) {
	res, err := r.Run(ctx, Cmd{Dir: dir, Sub: "symbolic-ref", Args: []string{"HEAD"}, ReadOnly: true})
	if err != nil {
		return "", err
	}
	branch, ok := strings.CutPrefix(strings.TrimSpace(string(res.Stdout)), "refs/heads/")
	if !ok || branch == "" {
		return "", errors.New("git: HEAD does not point to a branch")
	}
	return branch, nil
}

// OriginURL returns the address of the remote "origin" as the repository in dir names it, an
// error when there is none. It can hold a password: checking it is the caller's part.
func (r *Runner) OriginURL(ctx context.Context, dir string) (string, error) {
	res, err := r.Run(ctx, Cmd{Dir: dir, Sub: "config", Args: []string{"--local", "--get", "remote.origin.url"}, ReadOnly: true})
	return strings.TrimSpace(string(res.Stdout)), err
}

// Remote is the answer of ls-remote --symref for HEAD.
type Remote struct {
	Branch string // default branch name without refs/heads/
	Commit string
}

// LsRemoteSymref asks url for its default branch. dir is the working directory only.
func (r *Runner) LsRemoteSymref(ctx context.Context, dir, url string) (Remote, error) {
	return r.LsRemoteSymrefEnv(ctx, dir, url, nil)
}

// LsRemoteSymrefEnv is LsRemoteSymref with a trusted per-process credential environment for
// this call only, as CloneRequest.Env.
func (r *Runner) LsRemoteSymrefEnv(ctx context.Context, dir, url string, env map[string]string) (Remote, error) {
	if err := checkDir(dir); err != nil {
		return Remote{}, err
	}
	if err := r.checkURL(url); err != nil {
		return Remote{}, err
	}
	x, err := callEnv(env)
	if err != nil {
		return Remote{}, err
	}
	res, err := r.run(ctx, Cmd{Dir: dir, Sub: "ls-remote", Args: []string{"--symref", "--", url, "HEAD"}, ReadOnly: true}, x, nil)
	if err != nil {
		return Remote{}, err
	}
	var out Remote
	for _, l := range strings.Split(string(res.Stdout), "\n") {
		left, right, ok := strings.Cut(strings.TrimSpace(l), "\t")
		if !ok || right != "HEAD" {
			continue
		}
		if ref, isSym := strings.CutPrefix(left, "ref: refs/heads/"); isSym {
			out.Branch = ref
		} else if out.Commit == "" {
			out.Commit = left
		}
	}
	if out.Branch == "" && out.Commit == "" {
		return Remote{}, ErrNoHead
	}
	return out, nil
}

// capWriter keeps the first max bytes and drops the rest without ever blocking the child.
type capWriter struct {
	max       int
	buf       []byte
	truncated bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	n := min(len(p), max(w.max-len(w.buf), 0))
	w.buf = append(w.buf, p[:n]...)
	w.truncated = w.truncated || n < len(p)
	return len(p), nil
}

// lineWriter hands every \r- or \n-terminated segment to fn, which is how git separates
// progress updates. A segment longer than maxLine is cut.
type lineWriter struct {
	buf []byte
	fn  func(string)
}

const maxLine = 4096

func (w *lineWriter) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\r' || b == '\n' {
			w.flush()
		} else if len(w.buf) < maxLine {
			w.buf = append(w.buf, b)
		}
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	if len(w.buf) > 0 {
		w.fn(string(w.buf))
		w.buf = w.buf[:0]
	}
}

// exec starts git once and waits for it.
func (r *Runner) exec(ctx context.Context, path, dir string, argv []string, x perCall, onLine func(string)) (Result, error) {
	tctx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, path, argv...)
	cmd.Dir = dir
	cmd.Env = r.environ(x)
	if x.stdin != nil {
		cmd.Stdin = bytes.NewReader(x.stdin)
	}
	cmd.WaitDelay = 3 * time.Second // a last resort if a pipe stays open after the group is killed
	confineProcess(cmd)
	stdout := &capWriter{max: r.opts.MaxStdout}
	stderr := &capWriter{max: r.opts.MaxStderr}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	var lines *lineWriter
	if onLine != nil {
		lines = &lineWriter{fn: onLine}
		cmd.Stderr = io.MultiWriter(stderr, lines)
	}

	start := time.Now()
	err := cmd.Run()
	if lines != nil {
		lines.flush()
	}
	res := Result{
		ExitCode:        cmd.ProcessState.ExitCode(),
		Stdout:          stdout.buf,
		Stderr:          clean(stderr),
		StdoutTruncated: stdout.truncated,
		StderrTruncated: stderr.truncated,
		Duration:        time.Since(start),
	}
	r.log.Debug("git finished", "sub", subcommand(argv), "exit", res.ExitCode, "duration", res.Duration,
		"stdout_truncated", res.StdoutTruncated, "stderr_truncated", res.StderrTruncated)

	switch {
	case err == nil:
		return res, nil
	case ctx.Err() != nil:
		return res, fmt.Errorf("git %s: %w", subcommand(argv), context.Cause(ctx))
	case tctx.Err() != nil:
		return res, fmt.Errorf("git %s: %w after %s", subcommand(argv), ErrTimeout, r.opts.Timeout)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return res, fmt.Errorf("git %s: %w", subcommand(argv), err)
	}
	text := string(res.Stderr)
	return res, &Error{Cause: CauseFromStderr(text), ExitCode: res.ExitCode, line: firstLine(text)}
}

// clean is the captured stderr without credentials; a cut line loses its open authority.
func clean(w *capWriter) []byte {
	if w.truncated {
		return []byte(stripCut(string(w.buf)))
	}
	return []byte(StripCredentials(string(w.buf)))
}

// subcommand names the subcommand of an argument list for logs and errors.
func subcommand(argv []string) string {
	if len(argv) > 1 && argv[0] == "--no-optional-locks" {
		return argv[1]
	}
	return argv[0]
}
