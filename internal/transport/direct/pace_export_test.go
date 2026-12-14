package direct

import (
	"log/slog"
	"net"
)

// AcceptPaced accepts one connection from ln through the direct listener's accept path.
func AcceptPaced(ln net.Listener) (net.Conn, error) {
	return (&limitListener{Listener: ln, log: slog.New(slog.DiscardHandler)}).Accept()
}
