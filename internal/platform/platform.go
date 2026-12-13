// Package platform is the OS common layer: interfaces, a registry the OS packages fill in
// their init, and an in-memory service manager for tests. It imports no OS package.
package platform

import (
	"errors"
	"fmt"
	"net"
	"sync"
)

// ErrUnsupported is returned by Current* when nothing is registered for the running OS.
var ErrUnsupported = errors.New("platform: not supported on this system")

// ErrNotInstalled is returned for a service operation on a name that is not installed.
var ErrNotInstalled = errors.New("platform: service not installed")

// ErrRunAsRoot is returned when the effective user is root and the force flag is absent.
var ErrRunAsRoot = errors.New("platform: refusing to run as root")

// ServiceSpec is what a service manager registers: its name (see ServiceName), the daemon
// binary and its arguments.
type ServiceSpec struct {
	Name    string
	Program string
	Args    []string
}

// ServiceStatus is the registered and running state of one service.
type ServiceStatus struct {
	Installed bool
	Running   bool
}

// ServiceManager registers and controls the per-user service.
type ServiceManager interface {
	Install(spec ServiceSpec) error
	Uninstall(name string) error
	Start(name string) error
	Stop(name string) error
	Restart(name string) error
	Status(name string) (ServiceStatus, error)
}

// MasterKeyProvider protects the per-server master key with the OS.
type MasterKeyProvider interface {
	MasterKey() ([]byte, error)
}

// Local is the owner-only local IPC channel (unix socket, Windows named pipe). The
// endpoint is Layout.Ctl or Layout.Hook.
type Local interface {
	Listen(endpoint string) (net.Listener, error)
	Dial(endpoint string) (net.Conn, error)
}

var registry struct {
	mu  sync.Mutex
	sm  ServiceManager
	key MasterKeyProvider
	loc Local
}

// RegisterServiceManager sets the service manager; nil unregisters it.
func RegisterServiceManager(m ServiceManager) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.sm = m
}

// CurrentServiceManager returns the registered service manager or ErrUnsupported.
func CurrentServiceManager() (ServiceManager, error) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.sm == nil {
		return nil, ErrUnsupported
	}
	return registry.sm, nil
}

// RegisterMasterKeyProvider sets the master key provider; nil unregisters it.
func RegisterMasterKeyProvider(p MasterKeyProvider) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.key = p
}

// CurrentMasterKeyProvider returns the registered provider or ErrUnsupported.
func CurrentMasterKeyProvider() (MasterKeyProvider, error) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.key == nil {
		return nil, ErrUnsupported
	}
	return registry.key, nil
}

// RegisterLocal sets the local IPC implementation; nil unregisters it.
func RegisterLocal(l Local) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.loc = l
}

// CurrentLocal returns the registered Local or ErrUnsupported.
func CurrentLocal() (Local, error) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.loc == nil {
		return nil, ErrUnsupported
	}
	return registry.loc, nil
}

// CheckNotRoot refuses euid 0 unless force is set. A negative euid (Windows, where
// os.Geteuid returns -1) never refuses: the Windows elevation check lives in its OS package.
func CheckNotRoot(euid int, force bool) error {
	if euid == 0 && !force {
		return fmt.Errorf("%w: run as a normal user, or pass --force-root", ErrRunAsRoot)
	}
	return nil
}

var elevation struct {
	mu    sync.Mutex
	check func() (bool, error)
}

// RegisterElevationCheck installs the OS check for a process running with administrator
// rights (the Windows elevated token); nil removes it. Unix needs none: CheckNotRoot reads
// the euid.
func RegisterElevationCheck(f func() (bool, error)) {
	elevation.mu.Lock()
	defer elevation.mu.Unlock()
	elevation.check = f
}

// CheckNotElevated refuses an elevated process unless force is set. It does nothing when
// no check is registered, and it fails closed when the check cannot read the token.
func CheckNotElevated(force bool) error {
	if force {
		return nil
	}
	elevation.mu.Lock()
	f := elevation.check
	elevation.mu.Unlock()
	if f == nil {
		return nil
	}
	elevated, err := f()
	if err != nil {
		return fmt.Errorf("platform: cannot tell whether the process is elevated: %w", err)
	}
	if elevated {
		return fmt.Errorf("%w: run as a normal user, or pass --force-root", ErrRunAsRoot)
	}
	return nil
}

// ServiceCall is one recorded operation of the fake service manager.
type ServiceCall struct {
	Op   string
	Name string
}

// FakeServiceManager is an in-memory ServiceManager for tests of install, update and doctor.
type FakeServiceManager struct {
	mu      sync.Mutex
	specs   map[string]ServiceSpec
	running map[string]bool
	calls   []ServiceCall

	detached []DetachSpec           // StartDetached calls, kept out of calls
	onDetach func(DetachSpec) error // the StartDetached hook, nil runs nothing
}

// NewFakeServiceManager returns an empty fake.
func NewFakeServiceManager() *FakeServiceManager {
	return &FakeServiceManager{specs: map[string]ServiceSpec{}, running: map[string]bool{}}
}

// Install registers a service; installing a name again replaces its spec and keeps its state.
func (f *FakeServiceManager) Install(spec ServiceSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, ServiceCall{Op: "install", Name: spec.Name})
	f.specs[spec.Name] = spec
	return nil
}

// Uninstall removes a service.
func (f *FakeServiceManager) Uninstall(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("uninstall", name); err != nil {
		return err
	}
	delete(f.specs, name)
	delete(f.running, name)
	return nil
}

// Start marks a service running.
func (f *FakeServiceManager) Start(name string) error { return f.setRunning("start", name, true) }

// Stop marks a service stopped.
func (f *FakeServiceManager) Stop(name string) error { return f.setRunning("stop", name, false) }

// Restart stops and starts a service.
func (f *FakeServiceManager) Restart(name string) error { return f.setRunning("restart", name, true) }

func (f *FakeServiceManager) setRunning(op, name string, running bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record(op, name); err != nil {
		return err
	}
	f.running[name] = running
	return nil
}

// record lists the call and fails with ErrNotInstalled when name is not installed.
// The caller holds f.mu.
func (f *FakeServiceManager) record(op, name string) error {
	f.calls = append(f.calls, ServiceCall{Op: op, Name: name})
	if _, ok := f.specs[name]; !ok {
		return fmt.Errorf("%w: %s", ErrNotInstalled, name)
	}
	return nil
}

// Status reports a service; an unknown name is not installed and not an error.
func (f *FakeServiceManager) Status(name string) (ServiceStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.specs[name]
	return ServiceStatus{Installed: ok, Running: ok && f.running[name]}, nil
}

// Spec returns the spec a service was installed with.
func (f *FakeServiceManager) Spec(name string) (ServiceSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.specs[name]
	return s, ok
}

// Calls returns every Install, Uninstall, Start, Stop and Restart in call order
// (Op is "install", "uninstall", "start", "stop", "restart"); Status calls are not listed.
func (f *FakeServiceManager) Calls() []ServiceCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ServiceCall(nil), f.calls...)
}
