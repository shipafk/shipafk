// Package install is the per-user install and uninstall of the daemon (SPEC F-05, 6.6):
// both binaries are copied to a stable per-user directory, the data layout, the server keys
// and config.json are created, and the per-user service is registered and started through
// the platform layer. Every machine fact reaches Run and Uninstall through Env, so tests
// inject fakes and never touch the real service manager, keychain or home directory.
package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/secret"
)

// forceRootKey is the environment variable the platform service managers read to accept a
// root install; forceRootArg is what a forced service passes to the daemon.
const (
	forceRootKey = brand.EnvPrefix + "FORCE_ROOT"
	forceRootArg = "--force-root"
)

// Options are the flags of `install`. Empty fields keep the config.json value, or the
// config.Default value on a first install, except the direct flags (DirectDomain, TLSCert,
// TLSKey, BehindProxy): giving any of them replaces the whole direct configuration with
// exactly what was given (D-60). A BehindProxyPort given alone changes only that port.
type Options struct {
	WorkspaceRoot   string // --workspace-root
	Relay           string // --relay
	DirectDomain    string // --direct-domain
	TLSCert         string // --tls-cert
	TLSKey          string // --tls-key
	BehindProxy     bool   // --behind-proxy
	BehindProxyPort int    // --behind-proxy-port; 0 means not given
	ForceRoot       bool   // --force-root
}

// Env is everything install and uninstall take from the machine. A nil or zero field means
// the real thing; tests set every field they care about.
type Env struct {
	Home       string                                           // the user's home directory
	Getenv     func(string) string                              // environment lookup for the layout
	Setenv     func(key, value string) error                    // sets <EnvPrefix>FORCE_ROOT for --force-root
	Geteuid    func() int                                       // effective user id; nil means os.Geteuid
	Executable func() (string, error)                           // the running CLI; the daemon sits beside it
	Service    platform.ServiceManager                          // the per-user service manager
	MasterKey  secret.MasterKeyProvider                         // protects the master key
	Probe      func(ctx context.Context, endpoint string) error // nil when the control endpoint answers
	Timeout    time.Duration                                    // how long to wait for the control endpoint
	Interval   time.Duration                                    // pause between probes
	Out        io.Writer                                        // progress and the pairing next step
}

// resolve fills every unset field with the real machine.
func (e Env) resolve() (Env, error) {
	if e.Home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return e, fmt.Errorf("no home directory: %w", err)
		}
		e.Home = h
	}
	if e.Getenv == nil {
		e.Getenv = os.Getenv
	}
	if e.Setenv == nil {
		e.Setenv = os.Setenv
	}
	if e.Geteuid == nil {
		e.Geteuid = os.Geteuid
	}
	if e.Executable == nil {
		e.Executable = func() (string, error) {
			p, err := os.Executable()
			if err != nil {
				return "", err
			}
			return filepath.EvalSymlinks(p)
		}
	}
	var err error
	if e.Service == nil {
		if e.Service, err = platform.CurrentServiceManager(); err != nil {
			return e, fmt.Errorf("service manager: %w", err)
		}
	}
	if e.MasterKey == nil {
		if e.MasterKey, err = platform.CurrentMasterKeyProvider(); err != nil {
			return e, fmt.Errorf("master key provider: %w", err)
		}
	}
	if e.Probe == nil {
		e.Probe = func(ctx context.Context, endpoint string) error {
			return ctl.Call(ctx, endpoint, "status", nil, nil)
		}
	}
	if e.Timeout <= 0 {
		e.Timeout = 60 * time.Second
	}
	if e.Interval <= 0 {
		e.Interval = 500 * time.Millisecond
	}
	if e.Out == nil {
		e.Out = io.Discard
	}
	return e, nil
}

// BinDir is the per-user directory the binaries are installed to on goos: ~/.local/bin on
// Linux and macOS, %LOCALAPPDATA%\Programs\<data dir name> on Windows. It is built with
// the separator of goos, whatever the host is.
func BinDir(goos string, getenv func(string) string, home string) string {
	if goos != "windows" {
		return home + "/.local/bin"
	}
	base := getenv("LOCALAPPDATA")
	if base == "" {
		base = home + `\AppData\Local`
	}
	return strings.TrimRight(base, `\`) + `\Programs\` + brand.DataDir
}

// exeName is the file name of a binary on the running OS.
func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// checked validates the flags before anything is touched and makes the workspace root absolute.
func (o Options) checked() (Options, error) {
	switch {
	case (o.TLSCert == "") != (o.TLSKey == ""):
		return o, errors.New("--tls-cert and --tls-key come as a pair")
	case o.BehindProxy && o.TLSCert != "":
		return o, errors.New("--behind-proxy cannot be combined with --tls-cert and --tls-key: the proxy terminates TLS")
	case o.BehindProxyPort < 0 || o.BehindProxyPort > 65535:
		return o, fmt.Errorf("--behind-proxy-port %d is outside 1..65535", o.BehindProxyPort)
	}
	for _, f := range []*string{&o.TLSCert, &o.TLSKey} {
		if *f == "" {
			continue
		}
		abs, err := filepath.Abs(*f)
		if err != nil {
			return o, fmt.Errorf("certificate file %q: %w", *f, err)
		}
		*f = abs
	}
	if o.Relay != "" {
		u, err := url.Parse(o.Relay)
		if err != nil || (u.Scheme != "wss" && u.Scheme != "ws") || u.Host == "" {
			return o, fmt.Errorf("--relay %q is not a ws:// or wss:// URL", o.Relay)
		}
	}
	if o.WorkspaceRoot != "" {
		abs, err := filepath.Abs(o.WorkspaceRoot)
		if err != nil {
			return o, fmt.Errorf("--workspace-root %q: %w", o.WorkspaceRoot, err)
		}
		o.WorkspaceRoot = abs
	}
	return o, nil
}

// Run installs for the current user and returns nil only when the service is registered,
// started and answering on its control endpoint. A failed step returns before the next one;
// binaries are replaced by rename only after both copies are complete, and the server keys,
// the database and paired devices of an earlier install are never replaced.
func Run(ctx context.Context, opts Options, env Env) error {
	e, err := env.resolve()
	if err != nil {
		return fmt.Errorf("install: %w", err)
	}
	if err := platform.CheckNotRoot(e.Geteuid(), opts.ForceRoot); err != nil {
		return err
	}
	if err := platform.CheckNotElevated(opts.ForceRoot); err != nil {
		return err
	}
	if opts, err = opts.checked(); err != nil {
		return fmt.Errorf("install: %w", err)
	}
	if opts.ForceRoot {
		if err := e.Setenv(forceRootKey, "1"); err != nil {
			return fmt.Errorf("install: %w", err)
		}
	}
	goos := runtime.GOOS
	name := platform.ServiceName(goos)
	if name == "" {
		return fmt.Errorf("install: %w", platform.ErrUnsupported)
	}
	l := platform.Paths(goos, e.Getenv, e.Home)
	binDir := BinDir(goos, e.Getenv, e.Home)

	// Both binaries must be in hand before anything is written.
	exe, err := e.Executable()
	if err != nil {
		return fmt.Errorf("install: cannot find the running %s binary: %w", brand.CLIBinary, err)
	}
	pairs := []binaryPair{
		{src: filepath.Join(filepath.Dir(exe), exeName(brand.DaemonBinary)), dst: filepath.Join(binDir, exeName(brand.DaemonBinary))},
		{src: exe, dst: filepath.Join(binDir, exeName(brand.CLIBinary))},
	}
	for _, p := range pairs {
		if fi, err := os.Stat(p.src); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("install: %s is missing or not a file; run the installer again to unpack both binaries (nothing was changed)", p.src)
		}
	}

	store, err := secret.New(e.MasterKey)
	if err != nil {
		return fmt.Errorf("install: %w; run '%s doctor' for the fix (nothing was changed)", err, brand.CLIBinary)
	}
	for _, d := range []string{l.Data, l.Keys, l.Run, l.Logs} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("install: create %s: %w", d, err)
		}
	}
	if _, err := store.LoadOrCreate(l.Keys); err != nil {
		return fmt.Errorf("install: server keys: %w", err)
	}
	if err := writeConfig(l.Config, e.Home, opts); err != nil {
		return err
	}

	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return fmt.Errorf("install: create %s: %w", binDir, err)
	}
	if err := placeBinaries(pairs, func() error {
		st, err := e.Service.Status(name)
		if err != nil || !st.Installed || !st.Running {
			return err
		}
		return e.Service.Stop(name)
	}); err != nil {
		return fmt.Errorf("install: %w", err)
	}
	fmt.Fprintf(e.Out, "Installed %s and %s in %s\n", brand.CLIBinary, brand.DaemonBinary, binDir)

	spec := platform.ServiceSpec{Name: name, Program: pairs[0].dst}
	if opts.ForceRoot {
		spec.Args = []string{forceRootArg}
	}
	hint := fmt.Sprintf("run '%s doctor' for the fix", brand.CLIBinary)
	if err := e.Service.Install(spec); err != nil {
		return fmt.Errorf("install: register the service: %w; %s", err, hint)
	}
	if err := e.Service.Start(name); err != nil {
		return fmt.Errorf("install: start the service: %w; %s", err, hint)
	}
	fmt.Fprintf(e.Out, "Service %s registered and started; waiting for %s to answer\n", name, brand.Name)
	if err := waitForDaemon(ctx, e, l.Ctl); err != nil {
		return fmt.Errorf("install: the service started but %w; %s, and '%s logs' for the daemon log", err, hint, brand.CLIBinary)
	}

	fmt.Fprintf(e.Out, "%s is running.\n", brand.Name)
	if !onPath(e.Getenv("PATH"), binDir) {
		fmt.Fprintf(e.Out, "Add %s to your PATH to run %s from any shell.\n", binDir, brand.CLIBinary)
	}
	fmt.Fprintf(e.Out, "\nNext step: pair your first device with\n  %s pair\n", brand.CLIBinary)
	return nil
}

// writeConfig creates config.json with the defaults on a first install. A later install
// keeps the file as it is and applies only the flags given; a file that cannot be read stops
// the install.
func writeConfig(path, home string, o Options) error {
	cfg, err := config.Load(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		cfg = config.Default(home)
	case err != nil:
		return fmt.Errorf("install: existing settings are unusable, fix or remove them: %w", err)
	}
	if o.WorkspaceRoot != "" {
		cfg.WorkspaceRoot = o.WorkspaceRoot
	}
	if o.Relay != "" {
		cfg.SetRelays(o.Relay) // the one relay given replaces the whole list
	}
	if o.DirectDomain != "" || o.TLSCert != "" || o.TLSKey != "" || o.BehindProxy {
		// D-60: a direct flag replaces the whole direct configuration with what was given.
		// acme_directory_url is test-only and no flag sets it, so it stays.
		cfg.DirectDomain, cfg.TLSCertFile, cfg.TLSKeyFile = o.DirectDomain, o.TLSCert, o.TLSKey
		cfg.BehindProxy, cfg.BehindProxyPort = o.BehindProxy, config.DefaultBehindProxyPort
	}
	if o.BehindProxyPort != 0 {
		cfg.BehindProxyPort = o.BehindProxyPort
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("install: %w", err)
	}
	if err := config.Save(path, cfg); err != nil {
		return fmt.Errorf("install: write settings: %w", err)
	}
	return nil
}

// waitForDaemon probes the control endpoint until it answers or e.Timeout is over.
func waitForDaemon(ctx context.Context, e Env, endpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, e.Timeout)
	defer cancel()
	for {
		err := e.Probe(ctx, endpoint)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the daemon did not answer within %s (last error: %v)", e.Timeout, err)
		case <-time.After(e.Interval):
		}
	}
}

// onPath reports whether dir is one of the entries of the PATH value.
func onPath(pathVar, dir string) bool {
	for _, p := range filepath.SplitList(pathVar) {
		if p != "" && filepath.Clean(p) == filepath.Clean(dir) {
			return true
		}
	}
	return false
}
