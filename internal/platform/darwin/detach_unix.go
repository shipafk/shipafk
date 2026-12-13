//go:build !windows

package darwin

import (
	"errors"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/platform"
)

// StartDetached starts spec.Program as a setsid child, outside the process group launchd
// kills when it restarts the LaunchAgent. The program must be an absolute path.
func (m *ServiceManager) StartDetached(spec platform.DetachSpec) error {
	if !filepath.IsAbs(spec.Program) {
		return errors.New("darwin: the update helper program is not an absolute path")
	}
	return platform.SpawnSession(spec.Program, spec.Args)
}
