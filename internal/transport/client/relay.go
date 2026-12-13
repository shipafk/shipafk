package client

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

// The relay pipe errors (PROTOCOL.md 10.2). Fixed text: safe to log.
var (
	// ErrServerOffline is a relay close with 4404: no daemon for the server_id, or the
	// daemon did not accept in time. A 1013 close (too many waiting clients, D-55) maps
	// here too, so the app retries or shows "Server offline".
	ErrServerOffline = errors.New("client: server offline")
	// ErrRateLimited is a relay close with 4429.
	ErrRateLimited = errors.New("client: relay rate limited")
	// ErrFairUse is a relay close with 4403.
	ErrFairUse = errors.New("client: relay fair-use limit")

	errRelayStatus = errors.New("client: relay sent an unexpected status message")
)

// RelayDialer dials a relay client pipe, GET /v1/client/{server_id}: the URL passed to
// Dial is the full pipe URL. It returns once the relay sent status waiting and then
// connected, with the socket ready for the Noise handshake and conn.LinkRelay.
type RelayDialer struct{}

// Dial implements Dialer.
func (RelayDialer) Dial(ctx context.Context, url string) (*conn.Socket, conn.Link, error) {
	ws, err := relayclient.Dial(ctx, url)
	if err != nil {
		return nil, 0, err
	}
	for _, want := range []string{"waiting", "connected"} {
		typ, msg, err := ws.Read(ctx)
		if err != nil {
			_ = ws.CloseNow()
			return nil, 0, relayClosed(err)
		}
		var st struct {
			Status string `json:"status"`
		}
		if typ != websocket.MessageText || json.Unmarshal(msg, &st) != nil || st.Status != want {
			_ = ws.Close(websocket.StatusPolicyViolation, "unexpected status")
			return nil, 0, errRelayStatus
		}
	}
	return conn.NewSocket(ws), conn.LinkRelay, nil
}

// relayClosed maps the close codes of PROTOCOL.md 10.2 to the typed errors.
func relayClosed(err error) error {
	switch websocket.CloseStatus(err) {
	case 4404, websocket.StatusTryAgainLater:
		return ErrServerOffline
	case 4429:
		return ErrRateLimited
	case 4403:
		return ErrFairUse
	}
	return err
}
