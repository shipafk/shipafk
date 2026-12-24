package doctor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // the "sqlite" driver, pure Go

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/darwin"
	"github.com/shipafk/shipafk/internal/secret"
)

const (
	gitRequired   = "2.40"
	gitMajor      = 2
	gitMinor      = 40
	maxClockSkew  = 5 * time.Minute // SPEC 6.2
	gib           = 1 << 30
	minFreeBytes  = 1 * gib // under this the disk check fails
	minFreeFactor = 10      // under 1/10 of the volume the disk check warns
)

// The wrapped server key files under keys/ (written by internal/secret).
var keyNames = []string{"server_sign.key", "server_noise.key"}

// builtins is the fixed check list of env. The relay and clock checks share one request.
func builtins(env Env) []Check {
	probe := &relayProbe{env: env}
	cs := []Check{
		{CheckGit, func(context.Context) Result { return gitCheck(env) }},
		{CheckService, func(context.Context) Result { return serviceCheck(env) }},
	}
	if env.GOOS == "linux" {
		cs = append(cs, Check{CheckLinger, func(context.Context) Result { return lingerCheck(env) }})
	}
	return append(cs,
		Check{CheckMasterKey, func(context.Context) Result { return masterKeyCheck(env) }},
		Check{CheckKeys, func(context.Context) Result { return keysCheck(env) }},
		Check{CheckDatabase, func(ctx context.Context) Result { return databaseCheck(ctx, env) }},
		Check{CheckDaemon, func(ctx context.Context) Result { return daemonCheck(ctx, env) }},
		Check{CheckDisk, func(context.Context) Result { return diskCheck(env) }},
		Check{CheckConfig, func(context.Context) Result { return configCheck(env) }},
		Check{CheckRelay, probe.relay},
		Check{CheckClock, probe.clock},
	)
}

var installFix = brand.CLIBinary + " install"

// modesMatter is false where file modes are not permissions (Windows uses ACLs).
func (e Env) modesMatter() bool { return e.GOOS != "windows" && runtime.GOOS != "windows" }

// tooWide reports whether the permission bits of fi go beyond allowed.
func tooWide(fi fs.FileInfo, allowed fs.FileMode) bool { return fi.Mode().Perm()&^allowed != 0 }

var gitVersion = regexp.MustCompile(`git version (\d+)\.(\d+)(\.\d+)*`)

func gitCheck(env Env) Result {
	fix := gitCommand(env)
	out, code, err := env.Run("git", "--version")
	if err != nil || code != 0 {
		why := "git did not run"
		if err != nil {
			why = err.Error()
		}
		return Result{Fail, fmt.Sprintf("git not found or not working (%s); version %s or newer is required", why, gitRequired), fix}
	}
	m := gitVersion.FindStringSubmatch(string(out))
	if m == nil {
		return Result{Fail, fmt.Sprintf("cannot read a version from git --version; version %s or newer is required", gitRequired), fix}
	}
	found := strings.TrimPrefix(m[0], "git version ")
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < gitMajor || major == gitMajor && minor < gitMinor {
		return Result{Fail, fmt.Sprintf("git %s found, %s or newer required", found, gitRequired), fix}
	}
	return Result{OK, "git " + found, ""}
}

func serviceCheck(env Env) Result {
	name := platform.ServiceName(env.GOOS)
	if env.Services == nil || name == "" {
		return Result{Fail, "this OS has no per-user service manager", "run " + brand.DaemonBinary + " in a terminal or under your own supervisor"}
	}
	st, err := env.Services.Status(name)
	switch {
	case err != nil:
		return Result{Fail, fmt.Sprintf("cannot read the state of %s: %v", name, err), statusCommand(env.GOOS)}
	case !st.Installed:
		return Result{Fail, name + " is not installed", installFix}
	case !st.Running:
		return Result{Fail, name + " is installed but not running", startCommand(env.GOOS)}
	}
	return Result{OK, name + " is installed and running", ""}
}

var safeUser = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._@-]*$`)

// lingerCheck reads the lingering state; it never turns it on.
func lingerCheck(env Env) Result {
	if !safeUser.MatchString(env.User) {
		return Result{Warn, fmt.Sprintf("cannot check lingering: the user name %q is not usable in a command", env.User), ""}
	}
	fix := "sudo loginctl enable-linger " + env.User
	out, code, err := env.Run("loginctl", "show-user", env.User, "--property=Linger", "--value")
	if err != nil || code != 0 {
		return Result{Warn, "cannot read the lingering state with loginctl", fix}
	}
	if strings.TrimSpace(string(out)) != "yes" {
		return Result{Fail, "lingering is off, so the daemon stops when you log out and does not start at boot", fix}
	}
	return Result{OK, "lingering is on for " + env.User, ""}
}

// keyFilesPresent reports whether any wrapped server key exists: something is then wrapped
// by the master key, which must therefore exist already.
func keyFilesPresent(env Env) bool {
	for _, n := range keyNames {
		if _, err := os.Stat(filepath.Join(env.Layout.Keys, n)); err == nil {
			return true
		}
	}
	return false
}

// keychainItemNotFound is the exit status of security for errSecItemNotFound (-25300).
const keychainItemNotFound = 44

// keychainItemAbsent asks the security tool whether the master key item exists. The Keychain
// provider creates the item when, and only when, the Keychain answers that it is absent
// (that exit status), so only that answer needs this guard: every other outcome (the tool
// cannot run, the keychain is locked) makes the provider fail without creating anything.
// There is no -w, so the key itself is never read here.
func keychainItemAbsent(env Env) bool {
	tool := darwin.DefaultConfig(func(string) string { return "" }, "").Security
	_, code, err := env.Run(tool, "find-generic-password", "-s", brand.KeychainLabel, "-a", brand.KeychainLabel)
	return err == nil && code == keychainItemNotFound
}

// masterKeyCheck reads the master key through the provider, but only on a machine that
// already has one: the providers create a missing key on first use, and doctor creates
// nothing. On Linux and Windows that means the key file exists; on macOS (Keychain) it means
// key files exist that the key must open and the Keychain holds the item.
func masterKeyCheck(env Env) Result {
	path := filepath.Join(env.Layout.Data, "master.key")
	wrapped := keyFilesPresent(env)
	if env.GOOS == "darwin" {
		switch {
		case !wrapped:
			return Result{Warn, "not read: no server keys exist yet, so no master key has been created in the login keychain", installFix}
		case keychainItemAbsent(env):
			return Result{Fail, "the login keychain holds no master key item, so the files in keys/ cannot be opened",
				"restore the keychain item " + brand.KeychainLabel + " from a keychain backup; without it the server keys are unreadable"}
		}
	} else {
		fi, err := os.Stat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist) && wrapped:
			return Result{Fail, "the master key file is missing, so the files in keys/ cannot be opened",
				"restore " + path + " from a backup; without it the server keys are unreadable"}
		case errors.Is(err, fs.ErrNotExist):
			return Result{Warn, "no master key yet; it is created with the server keys", installFix}
		case err != nil:
			return Result{Fail, fmt.Sprintf("cannot read the master key file: %v", err), "make " + path + " readable by this user"}
		case env.GOOS == "linux" && env.modesMatter() && tooWide(fi, 0o600):
			return Result{Fail, fmt.Sprintf("the master key file is mode %04o, wider than 0600", fi.Mode().Perm()), "chmod 600 " + shq(path)}
		}
	}
	if env.MasterKey == nil {
		return Result{Fail, "this build has no master key provider for " + env.GOOS, "install a release build for this OS"}
	}
	key, err := env.MasterKey.MasterKey()
	defer clear(key)
	switch {
	case errors.Is(err, darwin.ErrKeychainUnavailable):
		return Result{Fail, fmt.Sprintf("the login keychain does not answer: %v", err),
			"unlock the login keychain: security unlock-keychain ~/Library/Keychains/login.keychain-db"}
	case err != nil:
		return Result{Fail, fmt.Sprintf("the master key cannot be read: %v", err), "check " + path + " and the account that owns it"}
	case len(key) != secret.MasterKeySize:
		return Result{Fail, fmt.Sprintf("the master key is %d bytes, want %d", len(key), secret.MasterKeySize), "restore the master key from a backup"}
	}
	return Result{OK, "master key readable", ""}
}

// keysCheck reports the modes of keys/ and its files and a half-present pair. It changes
// and creates nothing.
func keysCheck(env Env) Result {
	dir := env.Layout.Keys
	di, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return Result{Warn, "no keys directory yet; the server keys are created by " + installFix, installFix}
	}
	if err != nil {
		return Result{Fail, fmt.Sprintf("cannot read the keys directory: %v", err), "make " + dir + " readable by this user"}
	}
	var missing, wide, fixes []string
	for _, n := range keyNames {
		p := filepath.Join(dir, n)
		fi, err := os.Stat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, n)
		case err != nil:
			return Result{Fail, fmt.Sprintf("cannot read %s: %v", n, err), "make " + p + " readable by this user"}
		case env.modesMatter() && tooWide(fi, 0o600):
			wide = append(wide, fmt.Sprintf("%s is mode %04o, wider than 0600", n, fi.Mode().Perm()))
			fixes = append(fixes, "chmod 600 "+shq(p))
		}
	}
	if len(missing) == 1 {
		return Result{Fail, fmt.Sprintf("%s is missing while the other key file exists; nothing is generated to complete the pair", missing[0]),
			"restore " + filepath.Join(dir, missing[0]) + " from a backup; the daemon will not start with only one of the two key files"}
	}
	if env.modesMatter() && tooWide(di, 0o700) {
		wide = append(wide, fmt.Sprintf("the keys directory is mode %04o, wider than 0700", di.Mode().Perm()))
		fixes = append(fixes, "chmod 700 "+shq(dir))
	}
	switch {
	case len(wide) > 0:
		return Result{Fail, strings.Join(wide, "; "), strings.Join(fixes, " && ")}
	case len(missing) == 2:
		return Result{Warn, "no server keys yet; they are created by " + installFix, installFix}
	}
	return Result{OK, "both server key files are present and owner-only", ""}
}

func databaseCheck(ctx context.Context, env Env) Result {
	path := env.Layout.DB
	base := filepath.Base(path)
	fi, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Result{Warn, base + " does not exist yet; the daemon creates it on first start", installFix}
	case err != nil:
		return Result{Fail, fmt.Sprintf("cannot read %s: %v", base, err), "make " + path + " readable by this user"}
	case env.modesMatter() && tooWide(fi, 0o600):
		return Result{Fail, fmt.Sprintf("%s is mode %04o, wider than 0600", base, fi.Mode().Perm()), "chmod 600 " + shq(path)}
	}
	version, ok, err := schemaVersion(ctx, path)
	switch {
	case err != nil:
		return Result{Fail, fmt.Sprintf("%s is not a readable database: %v", base, err),
			"restore " + path + " from a backup (migration backups sit next to it as " + base + ".bak-<version>)"}
	case !ok:
		return Result{Warn, base + " has no schema yet; the daemon applies the migrations on start", ""}
	}
	return Result{OK, fmt.Sprintf("%s at migration version %d", base, version), ""}
}

// schemaVersion reads meta.schema_version without writing anything. A database with a live
// write-ahead log is opened read-only so its newest pages are seen; any other is opened
// immutable, which creates no -wal or -shm file.
func schemaVersion(ctx context.Context, path string) (version int, ok bool, err error) {
	query := "mode=ro&immutable=1"
	if existing(path+"-wal") && existing(path+"-shm") {
		query = "mode=ro"
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: query}
	if runtime.GOOS == "windows" {
		u.Path = "/" + u.Path
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return 0, false, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'meta'`).Scan(&n); err != nil {
		return 0, false, err
	}
	if n == 0 {
		return 0, false, nil
	}
	var v string
	err = db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	version, err = strconv.Atoi(v)
	if err != nil {
		return 0, false, errors.New("meta.schema_version is not a number")
	}
	return version, true, nil
}

func existing(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func daemonCheck(ctx context.Context, env Env) Result {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var rep struct {
		Version string `json:"version"`
	}
	err := ctl.Call(ctx, env.Layout.Ctl, "status", nil, &rep)
	var ce *ctl.Error
	switch {
	case err == nil:
		if rep.Version == "" {
			return Result{OK, "answering on its control endpoint", ""}
		}
		return Result{OK, "answering on its control endpoint, version " + rep.Version, ""}
	case errors.Is(err, ctl.ErrNotRunning):
		return Result{Fail, "the daemon is not running (nothing answers on its control endpoint); the other checks ran without it", startCommand(env.GOOS)}
	case errors.As(err, &ce):
		return Result{Fail, "the daemon answered with an error: " + ce.Message, brand.CLIBinary + " logs"}
	}
	return Result{Fail, fmt.Sprintf("cannot reach the daemon: %v", err), brand.CLIBinary + " logs"}
}

func diskCheck(env Env) Result {
	dir := env.Layout.Data
	for !existing(dir) && filepath.Dir(dir) != dir { // a fresh machine has no data directory yet
		dir = filepath.Dir(dir)
	}
	free, total, err := env.Disk(dir)
	if err != nil {
		return Result{Warn, fmt.Sprintf("cannot read the free disk space of %s: %v", dir, err), ""}
	}
	if total == 0 {
		return Result{Warn, "the volume holding " + dir + " reports no size", ""}
	}
	detail := fmt.Sprintf("%.1f GiB free of %.1f GiB (%.0f%%) on the volume holding %s",
		float64(free)/gib, float64(total)/gib, float64(free)/float64(total)*100, dir)
	fix := "free disk space on the volume holding " + dir + ": remove files you no longer need"
	switch {
	case free < minFreeBytes:
		return Result{Fail, detail + "; under 1 GiB", fix}
	case free < total/minFreeFactor:
		return Result{Warn, detail + "; under 10%", fix}
	}
	return Result{OK, detail, ""}
}

func configCheck(env Env) Result {
	path := env.Layout.Config
	base := filepath.Base(path)
	_, err := config.Load(path)
	switch {
	case err == nil:
		return Result{OK, base + " parses", ""}
	case errors.Is(err, fs.ErrNotExist):
		return Result{Warn, base + " does not exist yet; the defaults apply", installFix}
	}
	var se *json.SyntaxError
	reason := err.Error()
	if errors.As(err, &se) {
		reason = fmt.Sprintf("invalid JSON near byte %d", se.Offset) // never the text, which may hold a value
	}
	return Result{Fail, fmt.Sprintf("%s is not valid: %s", base, reason),
		"correct " + path + ": it must be one JSON object that uses only the keys the daemon knows"}
}

// relayProbe asks every relay for /healthz once, side by side; the relay check judges the
// answers and the clock check reads the Date header of one of them.
type relayProbe struct {
	env  Env
	once sync.Once
	res  Result
	date time.Time
}

func (p *relayProbe) run(ctx context.Context) { p.once.Do(func() { p.res = p.probe(ctx) }) }

func (p *relayProbe) relay(ctx context.Context) Result {
	p.run(ctx)
	return p.res
}

func (p *relayProbe) probe(ctx context.Context) Result {
	env := p.env
	configPath := env.Layout.Config
	base := filepath.Base(configPath)
	relays := config.DefaultRelays()
	cfg, err := config.Load(configPath)
	switch {
	case err == nil:
		relays = cfg.Relays()
	case errors.Is(err, fs.ErrNotExist): // the default relays apply
	default:
		return Result{Warn, "not checked: " + base + " does not parse (see the config check)", ""}
	}
	if len(relays) == 0 {
		return Result{Warn, "no relay_url is set in " + base + "; nothing to check", ""}
	}

	answers := make([]relayAnswer, len(relays))
	var wg sync.WaitGroup
	for i, raw := range relays {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = askRelay(ctx, env, raw)
		}()
	}
	wg.Wait()

	var answering, problems []string
	usable := false
	for i, a := range answers {
		if p.date.IsZero() {
			p.date = a.date // the first of the list that has one
		}
		switch {
		case a.host == "":
			name := "relay_url in " + base
			if len(relays) > 1 {
				name = fmt.Sprintf("entry %d of %s", i+1, name)
			}
			problems = append(problems, name+" is not a usable address")
			continue
		case a.problem == "":
			answering = append(answering, a.host)
		default:
			problems = append(problems, a.problem)
		}
		usable = true
	}

	fix := "check this machine's network connection, then that relay_url in " + configPath + " names a running relay"
	switch {
	case len(problems) == 0:
		verb := "answers"
		if len(answering) > 1 {
			verb = "answer"
		}
		return Result{OK, strings.Join(answering, ", ") + " " + verb + " /healthz", ""}
	case len(answering) > 0:
		return Result{Warn, strings.Join(problems, "; "), fix}
	case !usable:
		fix = "set relay_url in " + configPath + " to a wss:// address"
	}
	return Result{Fail, strings.Join(problems, "; "), fix}
}

// relayAnswer is what one relay said to /healthz.
type relayAnswer struct {
	host    string    // host and port only; empty when the address is not usable
	problem string    // why it does not count as answering; empty when it does
	date    time.Time // of the Date header; zero without one
}

// askRelay asks the relay at raw for /healthz and waits at most 10 seconds.
func askRelay(ctx context.Context, env Env, raw string) relayAnswer {
	u, err := url.Parse(raw)
	if err != nil { // the error text would quote the address, so it is dropped
		u = &url.URL{}
	}
	scheme := map[string]string{"wss": "https", "https": "https", "ws": "http", "http": "http"}[strings.ToLower(u.Scheme)]
	if u.Hostname() == "" || scheme == "" {
		return relayAnswer{}
	}
	a := relayAnswer{host: u.Host}
	health := url.URL{Scheme: scheme, Host: u.Host, Path: "/healthz"} // host only: no userinfo, path or query
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := env.Get(ctx, health.String())
	if err != nil {
		a.problem = fmt.Sprintf("%s is not reachable: %v", u.Host, err)
		return a
	}
	defer resp.Body.Close()
	if t, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		a.date = t
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		a.problem = fmt.Sprintf("%s answered %d to /healthz", u.Host, resp.StatusCode)
	}
	return a
}

func (p *relayProbe) clock(ctx context.Context) Result {
	p.run(ctx)
	if p.date.IsZero() {
		return Result{Warn, "not checked: the relay gave no time (see the relay check)", ""}
	}
	skew := p.env.Now().Sub(p.date)
	side := "ahead of"
	if skew < 0 {
		skew, side = -skew, "behind"
	}
	skew = skew.Round(time.Second)
	if skew > maxClockSkew {
		return Result{Fail, fmt.Sprintf("this clock is %s %s the relay's, more than %s", skew, side, maxClockSkew), clockCommand(p.env.GOOS)}
	}
	return Result{OK, fmt.Sprintf("within %s of the relay's clock", skew), ""}
}
