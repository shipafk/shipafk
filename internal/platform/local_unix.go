//go:build !windows

package platform

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
)

// unixLocal is the Local of Linux and macOS: a unix socket in a 0700 directory, itself 0600.
type unixLocal struct{}

func init() { RegisterLocal(unixLocal{}) }

// Listen binds endpoint. The directory is created and forced to 0700 before the socket
// exists, so no other user can reach it between bind and chmod. A stale socket left by a
// dead daemon is replaced; a live one is an error.
func (unixLocal) Listen(endpoint string) (net.Listener, error) {
	if err := CheckSocketPath(runtime.GOOS, endpoint); err != nil {
		return nil, err
	}
	dir := filepath.Dir(endpoint)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(endpoint); err == nil && fi.Mode().Type() == os.ModeSocket {
		if c, err := net.Dial("unix", endpoint); err == nil {
			c.Close()
			return nil, fmt.Errorf("platform: %s is in use by another process", endpoint)
		}
		if err := os.Remove(endpoint); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", endpoint)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(endpoint, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Dial connects to endpoint.
func (unixLocal) Dial(endpoint string) (net.Conn, error) {
	if err := CheckSocketPath(runtime.GOOS, endpoint); err != nil {
		return nil, err
	}
	return net.Dial("unix", endpoint)
}
