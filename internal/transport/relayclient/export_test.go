package relayclient

import (
	"context"
	"net"
	"net/http"
)

// DialRound dials addr through the HTTP transport c uses for its control and accept rounds.
func DialRound(ctx context.Context, c *Client, addr string) (net.Conn, error) {
	return c.http.Transport.(*http.Transport).DialContext(ctx, "tcp", addr)
}
