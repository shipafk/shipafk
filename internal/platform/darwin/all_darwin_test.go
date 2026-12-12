package darwin_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/platform"
	_ "github.com/shipafk/shipafk/internal/platform/all"
	"github.com/shipafk/shipafk/internal/platform/darwin"
)

// macOS only (file name suffix): with internal/platform/all imported, as cmd/daemon and
// cmd/cli do, the darwin providers are registered and the daemon no longer fails with
// platform.ErrUnsupported. Registration touches neither the Keychain nor launchd.
func TestF05_A1_platformAllRegistersTheDarwinProviders(t *testing.T) {
	sm, err := platform.CurrentServiceManager()
	if err != nil {
		t.Fatalf("CurrentServiceManager: %v", err)
	}
	if _, ok := sm.(*darwin.ServiceManager); !ok {
		t.Errorf("service manager is %T, want *darwin.ServiceManager", sm)
	}
	kp, err := platform.CurrentMasterKeyProvider()
	if err != nil {
		t.Fatalf("CurrentMasterKeyProvider: %v", err)
	}
	if _, ok := kp.(*darwin.KeychainProvider); !ok {
		t.Errorf("master key provider is %T, want *darwin.KeychainProvider", kp)
	}
	if _, err := platform.CurrentLocal(); err != nil {
		t.Errorf("CurrentLocal: %v", err)
	}
}
