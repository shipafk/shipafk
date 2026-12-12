// Package doctor checks the machine and prints a fix for each failure (SPEC F-05).
//
// Every machine fact reaches the checks through Env, so tests inject fakes. Doctor is
// read-only: it never creates a key, a directory, a database or a config file, never
// changes a mode and never starts or stops the service. It names no agent and no listener:
// other packages add their checks with Register.
package doctor

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// Level is the outcome of one check.
type Level int

// The three outcomes: OK and Warn exit 0, Fail exits non-zero and always carries a Fix.
const (
	OK Level = iota
	Warn
	Fail
)

func (l Level) String() string {
	switch l {
	case OK:
		return "ok"
	case Warn:
		return "warn"
	}
	return "fail"
}

// Names of the built-in checks (the Item.Name of the report).
const (
	CheckGit       = "git"
	CheckService   = "service"
	CheckLinger    = "linger"
	CheckMasterKey = "master key"
	CheckKeys      = "key files"
	CheckDatabase  = "database"
	CheckDaemon    = "daemon"
	CheckDisk      = "disk"
	CheckConfig    = "config"
	CheckRelay     = "relay"
	CheckClock     = "clock"
)

// Result is what one check found: Detail says what was seen, Fix is the exact command or
// step for a failure.
type Result struct {
	Level  Level
	Detail string
	Fix    string
}

// Check is one named check; other slices register theirs (the agent and listener checks).
type Check struct {
	Name string
	Run  func(ctx context.Context) Result
}

// Item is one line of the report.
type Item struct {
	Name string
	Result
}

// Report is every check that ran, built-ins first, then the registered ones in order.
type Report struct{ Items []Item }

// Failed counts the failing items.
func (r Report) Failed() int {
	n := 0
	for _, it := range r.Items {
		if it.Level == Fail {
			n++
		}
	}
	return n
}

// Runner runs one command given as an argument list, never a shell string.
type Runner func(name string, args ...string) (output []byte, code int, err error)

// ExecRunner runs the command through os/exec: a non-zero exit is a code, not an error.
func ExecRunner(name string, args ...string) ([]byte, int, error) {
	out, err := exec.Command(name, args...).Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, ee.ExitCode(), nil
	}
	if err != nil {
		return nil, -1, err
	}
	return out, 0, nil
}

// Env is the machine as the built-in checks see it; every field is injectable.
type Env struct {
	GOOS      string                                                        // the OS the fixes are written for
	User      string                                                        // login name, for the lingering check
	Layout    platform.Layout                                               // data directory, keys, database, config, control endpoint
	Run       Runner                                                        // git --version, loginctl
	ReadFile  func(path string) ([]byte, error)                             // /etc/os-release
	Services  platform.ServiceManager                                       // nil when the OS has none
	MasterKey platform.MasterKeyProvider                                    // nil when the OS has none
	Get       func(ctx context.Context, url string) (*http.Response, error) // relay /healthz and its Date header
	Disk      func(path string) (free, total uint64, err error)             // free and total bytes of the file system holding path
	Now       func() time.Time
}

// SystemEnv is the real machine of the current user. The service manager and the master
// key provider are the ones the OS packages registered; they are nil when none is.
func SystemEnv() (Env, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Env{}, fmt.Errorf("no home directory: %w", err)
	}
	env := Env{
		GOOS:     runtime.GOOS,
		Layout:   platform.Paths(runtime.GOOS, os.Getenv, home),
		Run:      ExecRunner,
		ReadFile: os.ReadFile,
		Disk:     diskUsage,
		Now:      time.Now,
	}
	if u, err := user.Current(); err == nil {
		env.User = u.Username
	}
	env.Services, _ = platform.CurrentServiceManager()
	env.MasterKey, _ = platform.CurrentMasterKeyProvider()
	client := &http.Client{Timeout: 10 * time.Second}
	env.Get = func(ctx context.Context, url string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		return client.Do(req)
	}
	return env, nil
}

// Registry holds the checks other slices register; Run always runs the built-in checks first.
type Registry struct {
	mu     sync.Mutex
	checks []Check
}

// NewRegistry returns a registry with no registered checks.
func NewRegistry() *Registry { return &Registry{} }

// Register adds a check to r; a check needs a name and a Run function.
func (r *Registry) Register(c Check) {
	if c.Name == "" || c.Run == nil {
		panic("doctor: a check needs a name and a Run function")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks = append(r.checks, c)
}

// Run runs the built-in checks of env, then the registered ones.
func (r *Registry) Run(ctx context.Context, env Env) Report {
	r.mu.Lock()
	registered := append([]Check(nil), r.checks...)
	r.mu.Unlock()
	var rep Report
	for _, c := range append(builtins(env), registered...) {
		rep.Items = append(rep.Items, Item{Name: c.Name, Result: c.Run(ctx)})
	}
	return rep
}

// Command is the doctor command: it runs, prints one line per check with ok, warn or fail
// and a fix under each failure, and returns 0, or 1 when any check failed, or 2 for a usage error.
func (r *Registry) Command(args []string, stdout, stderr io.Writer, env Env) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprintf(stdout, "Usage: %s doctor\n\nChecks git, the service, the keys, the database, the daemon, the disk, the config,\nthe relay and the clock, and prints the exact fix for each failure.\nExit status: 0 when nothing failed, 1 when a check failed, 2 for a usage error.\n", brand.CLIBinary)
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "%s doctor: %v\n", brand.CLIBinary, err)
		return 2
	case fs.NArg() > 0:
		fmt.Fprintf(stderr, "%s doctor: takes no arguments, got %q\n", brand.CLIBinary, fs.Arg(0))
		return 2
	}

	rep := r.Run(context.Background(), env)
	warned := 0
	for _, it := range rep.Items {
		fmt.Fprintf(stdout, "%-4s  %-11s  %s\n", it.Level, it.Name, it.Detail)
		if it.Fix != "" {
			fmt.Fprintf(stdout, "      fix: %s\n", it.Fix)
		}
		if it.Level == Warn {
			warned++
		}
	}
	switch failed := rep.Failed(); {
	case failed > 0:
		fmt.Fprintf(stdout, "\n%d of %d checks failed; run the fix shown under each.\n", failed, len(rep.Items))
		return 1
	case warned > 0:
		fmt.Fprintf(stdout, "\nNothing to fix; %d of %d checks gave a warning.\n", warned, len(rep.Items))
	default:
		fmt.Fprintf(stdout, "\nAll %d checks passed.\n", len(rep.Items))
	}
	return 0
}

// Default is the registry the daemon's and CLI's packages register into.
var Default = NewRegistry()

// Register adds a check to Default.
func Register(c Check) { Default.Register(c) }
