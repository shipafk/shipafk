package windows_test

import (
	"errors"
	"testing"

	xwin "golang.org/x/sys/windows"

	"github.com/shipafk/shipafk/internal/platform"
)

// Windows runner only (CI-RUNNERS): the elevation check this package registers is the one
// daemon.Run calls through platform.CheckNotElevated, and it reads the process token.
func TestF05_A1_registeredElevationCheckFollowsProcessToken(t *testing.T) {
	elevated := xwin.GetCurrentProcessToken().IsElevated()
	err := platform.CheckNotElevated(false)
	switch {
	case elevated && !errors.Is(err, platform.ErrRunAsRoot):
		t.Fatalf("elevated process: CheckNotElevated(false) = %v, want platform.ErrRunAsRoot", err)
	case !elevated && err != nil:
		t.Fatalf("non-elevated process: CheckNotElevated(false) = %v, want nil", err)
	}
	if err := platform.CheckNotElevated(true); err != nil {
		t.Errorf("CheckNotElevated(force) = %v, want nil", err)
	}
}
