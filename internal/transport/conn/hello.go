package conn

import (
	"context"
	"errors"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
)

// HelloServer is the hello result's server member.
type HelloServer struct {
	ID      string
	Name    string
	Version string
	OS      string
	Hosted  bool
}

// HelloMember is the hello result's member member.
type HelloMember struct {
	ID          string
	Role        rpc.Role
	DisplayName string
}

// HelloInfo is the hello result apart from server_time.
type HelloInfo struct {
	Server       HelloServer
	Member       HelloMember
	Capabilities []string
}

// ServerInfo supplies the hello result for the calling device.
type ServerInfo interface {
	HelloInfo(ctx context.Context, c rpc.Caller) (HelloInfo, error)
}

type helloServer struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	OS      string `json:"os"`
	Hosted  bool   `json:"hosted"`
}

type helloMember struct {
	ID          string `json:"id"`
	Role        string `json:"role"`
	DisplayName string `json:"display_name"`
}

type helloResult struct {
	Server       helloServer `json:"server"`
	Member       helloMember `json:"member"`
	Capabilities []string    `json:"capabilities"`
	ServerTime   int64       `json:"server_time"`
}

var errNotCaller = errors.New("conn: hello needs a paired device caller")

// RegisterHello serves hello on r: info's answer plus server_time, Unix ms of clk. The
// app compares server_time with its own clock; skew never blocks (PROTOCOL 6.4).
func RegisterHello(r *rpc.Router, info ServerInfo, clk clock.Clock) {
	r.Register("hello", func(ctx context.Context, req *rpc.Request) (any, error) {
		c, ok := req.Principal.(rpc.Caller)
		if !ok {
			return nil, errNotCaller
		}
		hi, err := info.HelloInfo(ctx, c)
		if err != nil {
			return nil, err
		}
		caps := hi.Capabilities
		if caps == nil {
			caps = []string{}
		}
		m := hi.Member
		return helloResult{
			Server:       helloServer(hi.Server),
			Member:       helloMember{ID: m.ID, Role: m.Role.String(), DisplayName: m.DisplayName},
			Capabilities: caps,
			ServerTime:   clk.Now().UnixMilli(),
		}, nil
	})
}
