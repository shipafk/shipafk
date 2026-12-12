//go:build !windows

package ctl

import (
	"fmt"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/platform"
)

// checkEndpoint accepts only a socket directly inside the absolute run directory, after
// cleaning, so "run/../x" or a path elsewhere is never bound.
func checkEndpoint(l platform.Layout) (string, error) {
	sock, run := filepath.Clean(l.Ctl), filepath.Clean(l.Run)
	if !filepath.IsAbs(run) || filepath.Dir(sock) != run {
		return "", fmt.Errorf("ctl: socket %q is not inside the run directory %q", l.Ctl, l.Run)
	}
	return sock, nil
}
