package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
)

// Terminals is what install and connect.start need from the terminal manager:
// *terminal.Manager implements both. OnExit registers a function the manager calls once for
// every terminal that ends; it must return quickly.
type Terminals interface {
	Open(ctx context.Context, c terminal.Caller, req terminal.OpenRequest) (terminal.Info, error)
	OnExit(fn func(terminal.Info))
}

const (
	// loginCols and loginRows are the size of a login terminal until the app attaches and resizes it.
	loginCols, loginRows = 80, 24
	// refreshTimeout bounds the status check that follows a login terminal's exit.
	refreshTimeout = 30 * time.Second
)

var (
	errInvalidParams = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The request is not valid."}
	errNoMethod      = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This integration has no such sign-in method."}
	errNoInstall     = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This integration has no install command for this operating system."}
	errSecretLater   = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "Signing in with a secret is not available yet."}
	errNoMember      = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "This integration cannot be connected for a member."}
	errNoTerminals   = &rpc.Error{Code: serverError, DataCode: "failed_precondition", Message: "Terminals are not available on this server."}
	errExhausted     = &rpc.Error{Code: serverError, DataCode: "resource_exhausted", Message: "This server is running the most terminals it can."}
)

// loginState tracks the terminals install and connect.start opened, so that their exit
// re-checks the row they belong to, and the checks still running.
type loginState struct {
	mu     sync.Mutex
	logins map[string]login // terminal id to its owner
	closed bool
	bg     sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc
}

// login is one such terminal. device is the device that opened it, and signIn says that
// connect.start opened it to sign in, not install to install.
type login struct {
	integration, member, device string
	signIn                      bool
}

// initLogins registers the exit hook on the terminal manager.
func (s *Service) initLogins() {
	s.login.logins = map[string]login{}
	s.login.ctx, s.login.cancel = context.WithCancel(context.Background())
	if s.cfg.Terminals != nil {
		s.cfg.Terminals.OnExit(s.loginExited)
	}
}

// Close cancels the status checks that follow login terminals and waits for them.
func (s *Service) Close() error {
	s.login.mu.Lock()
	s.login.closed = true
	s.login.mu.Unlock()
	s.login.cancel()
	s.login.bg.Wait()
	return nil
}

// loginExited is the terminal exit hook: when a terminal this service opened ends, the row
// of its integration and member is checked again, so it turns connected (or installed, after
// an install) or stays as it was. A sign-in terminal that ends with the tool signed in is
// recorded as integration.connect. Terminals the service did not open change nothing.
func (s *Service) loginExited(info terminal.Info) {
	s.login.mu.Lock()
	l, ok := s.login.logins[info.ID]
	delete(s.login.logins, info.ID)
	if !ok || s.login.closed {
		s.login.mu.Unlock()
		return
	}
	s.login.bg.Add(1)
	s.login.mu.Unlock()
	go func() {
		defer s.login.bg.Done()
		ctx, cancel := context.WithTimeout(s.login.ctx, refreshTimeout)
		defer cancel()
		var st State
		err := errors.New("integration: no manifest with that id")
		if m, ok := s.manifest(l.integration); ok {
			st, err = s.refresh(ctx, m, ScopeMember, l.member, false)
		}
		if err != nil {
			s.cfg.Logger.Warn("integration check after a login terminal failed", "integration", l.integration, "error", err)
			return
		}
		if l.signIn && st.Status == StatusConnected && s.cfg.Features != nil && s.cfg.Features.On(feature.Audit) {
			s.recordSignIn(context.WithoutCancel(ctx), l)
		}
	}()
}

// recordSignIn writes integration.connect for a sign-in through a login terminal. The tool
// has signed in by itself by now, so a failure can only be logged.
func (s *Service) recordSignIn(ctx context.Context, l login) {
	err := errors.New("integration: no audit recorder")
	if s.cfg.Audit != nil {
		err = s.cfg.Audit.Record(ctx, audit.Entry{
			MemberID: l.member, DeviceID: l.device, Action: "integration.connect", Target: l.integration,
			Detail: map[string]string{"scope": string(ScopeMember)},
		})
	}
	if err != nil {
		s.cfg.Logger.Error("a sign-in was not written to the audit log", "integration", l.integration, "error", err)
	}
}

// install is integration.install: it opens a login terminal that runs the manifest's install
// command for this operating system, as the OS user, in the member's home directory. The
// command is the manifest's argv, never a shell line.
func (s *Service) install(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errInvalidParams
	}
	m, ok := s.manifest(p.ID)
	if !ok {
		return nil, errNotFound
	}
	argv := m.Install[runtime.GOOS]
	if len(argv) == 0 {
		return nil, errNoInstall
	}
	if s.cfg.Features != nil && s.cfg.Features.On(feature.Connect) {
		if err := requiredPrograms(m.Requires); err != nil {
			return nil, err
		}
	}
	return s.openLogin(ctx, c, m, "Install "+m.Name, argv, false)
}

// requiredPrograms refuses when a program that a "runtime:<program>" entry names is not on
// the daemon's PATH. Entries of any other form are ignored.
func requiredPrograms(requires []string) error {
	for _, r := range requires {
		program, ok := strings.CutPrefix(r, "runtime:")
		if !ok || !idRe.MatchString(program) {
			continue
		}
		if _, err := exec.LookPath(program); err != nil {
			return &rpc.Error{Code: serverError, DataCode: "failed_precondition",
				Message: "This needs " + program + ". Install it first, for example under Language runtimes."}
		}
	}
	return nil
}

// connectStart is integration.connect.start. A pty method opens a login terminal running
// the method's command (a row in the error state may start again). A secret method answers
// the fields to fill, or failed_precondition while the connect switch is off.
func (s *Service) connectStart(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := callerOf(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		ID     string `json:"id"`
		Method string `json:"method"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errInvalidParams
	}
	m, ok := s.manifest(p.ID)
	if !ok {
		return nil, errNotFound
	}
	i := slices.IndexFunc(m.Auth.Methods, func(x Method) bool { return x.ID == p.Method })
	if i < 0 {
		return nil, errNoMethod
	}
	if len(m.Auth.Scope) > 0 && !slices.Contains(m.Auth.Scope, string(ScopeMember)) {
		return nil, errNoMember
	}
	switch meth := m.Auth.Methods[i]; meth.Type {
	case "pty":
		a, applies, err := s.agentMember(ctx, m, ScopeMember, c.MemberID())
		if err != nil {
			return nil, err
		}
		argv := meth.Command
		if applies {
			argv = atPath(argv, a.Path)
		}
		return s.openLogin(ctx, c, m, "Sign in to "+m.Name, argv, true)
	case "secret":
		if s.cfg.Features == nil || !s.cfg.Features.On(feature.Connect) {
			return nil, errSecretLater
		}
		fields := make([]connectField, 0, len(meth.Fields))
		for _, f := range meth.Fields {
			fields = append(fields, connectField(f))
		}
		return struct {
			Fields []connectField `json:"fields"`
		}{fields}, nil
	}
	return nil, errNoMethod
}

// connectField is one field of a connect.start answer (integration.json).
type connectField struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Secret bool   `json:"secret"`
}

// atPath replaces a first word that is the bare name of the program at path by path, so
// that a program outside PATH still starts. Any other command is returned as it is.
func atPath(argv []string, path string) []string {
	base := filepath.Base(path)
	if path == "" || len(argv) == 0 || argv[0] != strings.TrimSuffix(base, filepath.Ext(base)) {
		return argv
	}
	out := slices.Clone(argv)
	out[0] = path
	return out
}

// openLogin opens a login terminal for the caller in the member's home directory
// (<data>/members/<member id>, owner-only). The member environment comes from the terminal
// manager's EnvProvider. The terminal is registered before its exit can be reported.
func (s *Service) openLogin(ctx context.Context, c rpc.Caller, m Manifest, title string, argv []string, signIn bool) (any, error) {
	if s.cfg.Terminals == nil {
		return nil, errNoTerminals
	}
	home, err := MemberDir(s.cfg.DataDir, c.MemberID())
	if err != nil {
		return nil, err
	}
	for _, d := range []string{filepath.Dir(home), home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("integration: creating the member directory: %w", err)
		}
	}
	if err := os.Chmod(home, 0o700); err != nil {
		return nil, fmt.Errorf("integration: securing the member directory: %w", err)
	}
	s.login.mu.Lock()
	defer s.login.mu.Unlock()
	info, err := s.cfg.Terminals.Open(ctx, terminal.Caller{MemberID: c.MemberID(), Role: c.Role()}, terminal.OpenRequest{
		Kind: terminal.KindLogin, Title: title, Argv: slices.Clone(argv), Cwd: home, Cols: loginCols, Rows: loginRows,
	})
	switch {
	case errors.Is(err, terminal.ErrResourceExhausted):
		return nil, errExhausted
	case errors.Is(err, terminal.ErrPermissionDenied):
		return nil, errDenied
	case err != nil:
		return nil, err
	}
	s.login.logins[info.ID] = login{integration: m.ID, member: c.MemberID(), device: c.DeviceID(), signIn: signIn}
	return struct {
		TerminalID string `json:"terminal_id"`
	}{info.ID}, nil
}
