package linux_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/platform"
	_ "github.com/shipafk/shipafk/internal/platform/all"
	"github.com/shipafk/shipafk/internal/platform/linux"
)

// Linux only (file name suffix): with internal/platform/all imported, as cmd/daemon and
// cmd/cli do, the Linux providers are registered and the daemon no longer fails with
// platform.ErrUnsupported.
func TestF05_A1_platformAllRegistersTheLinuxProviders(t *testing.T) {
	sm, err := platform.CurrentServiceManager()
	if err != nil {
		t.Fatalf("CurrentServiceManager: %v", err)
	}
	if _, ok := sm.(*linux.ServiceManager); !ok {
		t.Errorf("service manager is %T, want *linux.ServiceManager", sm)
	}
	if _, err := platform.CurrentMasterKeyProvider(); err != nil {
		t.Errorf("CurrentMasterKeyProvider: %v", err)
	}
	if _, err := platform.CurrentLocal(); err != nil {
		t.Errorf("CurrentLocal: %v", err)
	}
}
