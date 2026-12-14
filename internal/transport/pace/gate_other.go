//go:build !darwin

package pace

import "net"

// gate is a pass-through: Linux applies TCP_NOTSENT_LOWAT inside sendmsg, and other OSes
// are not paced (D-62).
func gate(c net.Conn, _ *net.TCPConn) net.Conn { return c }
