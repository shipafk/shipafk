package platform

import (
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
)

// DetachSpec is a program a service manager starts outside the daemon's kill scope: Name
// is its unit, label or task name (UpdateHelperName), Program an absolute path.
type DetachSpec struct {
	Name, Program string
	Args          []string
}

// Detacher is the optional ability of a ServiceManager to start a program that survives a
// restart of the service (the update supervisor, F-05). A manager without it cannot
// install updates.
type Detacher interface {
	StartDetached(DetachSpec) error
}

// UpdateHelperSuffix is appended to the service name to name the update helper.
const UpdateHelperSuffix = "-update"

// UpdateHelperName is the update helper's transient unit (linux), label (darwin) or task
// name (windows), derived from ServiceName; any other goos gets "".
func UpdateHelperName(goos string) string {
	switch goos {
	case "linux":
		return strings.TrimSuffix(brand.SystemdUnit, ".service") + UpdateHelperSuffix + ".service"
	case "darwin", "windows":
		return ServiceName(goos) + UpdateHelperSuffix
	}
	return ""
}

// StartDetached records spec and runs the OnDetach hook, if any, returning its error. It
// is kept out of Calls.
func (f *FakeServiceManager) StartDetached(spec DetachSpec) error {
	f.mu.Lock()
	f.detached = append(f.detached, spec)
	hook := f.onDetach
	f.mu.Unlock()
	if hook == nil {
		return nil
	}
	return hook(spec)
}

// OnDetach sets the hook StartDetached runs, outside the fake's lock.
func (f *FakeServiceManager) OnDetach(hook func(DetachSpec) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onDetach = hook
}

// Detached returns the specs StartDetached was called with, in order.
func (f *FakeServiceManager) Detached() []DetachSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]DetachSpec(nil), f.detached...)
}
