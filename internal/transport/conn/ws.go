// Package conn carries one connection: the WebSocket adapter, the Noise
// handshake driven over the socket and the secure transport of PROTOCOL 3.8.
package conn

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/coder/websocket"
)

// maxMessage is the largest WebSocket message (PROTOCOL 5). The library default is lower.
const maxMessage = 65535

// The read errors of PROTOCOL 4.4 row 1 that close the connection. Fixed strings: safe to log.
var (
	errText     = errors.New("conn: WebSocket text message")
	errOversize = errors.New("conn: WebSocket message over 65,535 bytes")
)

// Link says how a connection reached the daemon.
type Link uint8

// The two links.
const (
	LinkRelay Link = iota + 1
	LinkDirect
)

// Socket is one WebSocket connection: binary messages only, 65,535 bytes at most.
type Socket struct {
	ws *websocket.Conn
}

func newSocket(ws *websocket.Conn) *Socket {
	ws.SetReadLimit(maxMessage)
	return &Socket{ws: ws}
}

// Accept upgrades an HTTP request to a Socket.
func Accept(w http.ResponseWriter, r *http.Request) (*Socket, error) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return nil, err
	}
	return newSocket(ws), nil
}

// Dial opens a Socket to url.
func Dial(ctx context.Context, url string, header http.Header) (*Socket, error) {
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return nil, err
	}
	return newSocket(ws), nil
}

// NewSocket wraps a WebSocket the caller opened and already used for the text rounds of
// the relay (PROTOCOL.md section 10); from here on it carries binary messages only.
func NewSocket(ws *websocket.Conn) *Socket { return newSocket(ws) }

// Close closes the socket at once, without a close handshake.
func (s *Socket) Close() error { return s.ws.CloseNow() }

// read returns the next binary message. Cancelling ctx closes the socket (library
// behaviour); errText and errOversize mean the caller closes it.
func (s *Socket) read(ctx context.Context) ([]byte, error) {
	typ, msg, err := s.ws.Read(ctx)
	switch {
	case errors.Is(err, websocket.ErrMessageTooBig):
		return nil, errOversize
	case err != nil:
		return nil, err
	case typ != websocket.MessageBinary:
		return nil, errText
	}
	return msg, nil
}

func (s *Socket) write(ctx context.Context, msg []byte) error {
	return s.ws.Write(ctx, websocket.MessageBinary, msg)
}

// logRow logs a PROTOCOL 4.4 row 1 close. Other read errors (peer gone, cancelled)
// are not frame errors and are left to the caller. Never logs message bytes.
func logRow(log *slog.Logger, phase string, err error) {
	if errors.Is(err, errText) || errors.Is(err, errOversize) {
		log.Warn("conn: closing connection", "phase", phase, "reason", err.Error())
	}
}
