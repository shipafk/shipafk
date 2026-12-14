//go:build !darwin && !linux

package pace

import "net"

// set is not built for this OS: Windows pacing (ideal send backlog) is owed and must be
// checked on a real Windows host (D-62).
func set(*net.TCPConn) error { return ErrUnsupported }
