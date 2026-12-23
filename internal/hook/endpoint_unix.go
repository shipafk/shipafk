//go:build !windows

package hook

import (
	"fmt"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/platform"
)

// checkEndpoint accepts only a socket directly inside the absolute run directory, after
// cleaning, so "run/../x" or a path elsewhere is never bound. The platform unix Local
// sets the modes and replaces a stale socket.
func checkEndpoint(l platform.Layout) (string, error) {
	sock, run := filepath.Clean(l.Hook), filepath.Clean(l.Run)
	if !filepath.IsAbs(run) || filepath.Dir(sock) != run {
		return "", fmt.Errorf("hook: socket %q is not inside the run directory %q", l.Hook, l.Run)
	}
	return sock, nil
}
