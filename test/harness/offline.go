package harness

import (
	"context"
	"errors"
	"net"
	"net/http"
)

var errOffline = errors.New("harness: tests reach this computer only")

// A real daemon looks for a newer release, and server.update.start installs one. So a test
// binary with a rig dials nothing but this computer: the default transport, of which the
// product's clients are copies, refuses every other host. It is set before any test runs.
func init() {
	t := http.DefaultTransport.(*http.Transport)
	t.Proxy = nil
	var d net.Dialer
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return nil, errOffline
		}
		return d.DialContext(ctx, network, addr)
	}
}
