package preview

import (
	"context"
	"io"
)

// Channel is the server end of a tunnel channel; *conn.ServerChannel is one.
type Channel interface {
	io.ReadWriteCloser
	Ref() string // the tunnel id Dial returned
	Reset() error
}

// tunnelTable holds the tunnel ids not yet opened and the tunnels that are open.
type tunnelTable struct{}

func (*tunnelTable) close() {}

// Dial returns a one-time id of a tunnel to a port of the project.
func (s *Service) Dial(ctx context.Context, projectID string, port int) (string, error) {
	return "", errUnavailable
}

// Tunnel serves one tunnel channel. It resets the channel.
func (s *Service) Tunnel(ctx context.Context, ch Channel) {
	_ = ch.Reset()
}
