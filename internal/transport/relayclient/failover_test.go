package relayclient_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

// S47 (F-03 AC3): when the control socket of a relay instance dies, the pipes accepted
// through that instance end too (Serve's context, the accept socket and its goroutines),
// even if the dead instance left the pipe's TCP connection open and silent.
func TestF03_A3_pipesEndWhenTheirControlSocketDies(t *testing.T) {
	f := &fakeRelay{t: t, sec: testkit.NewSecrets(), accepts: map[string]int{}, ctl: make(chan *websocket.Conn, 16)}
	var controls atomic.Int32
	joined := make(chan struct{}, 1)
	pipeClosed := make(chan struct{})
	killCtl := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/server", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx := t.Context()
		if !f.auth(ctx, ws) {
			return
		}
		if controls.Add(1) == 1 {
			msg := `{"event":"client","conn":"c_` + strings.Repeat("0", 24) + `AB"}`
			if ws.Write(ctx, websocket.MessageText, []byte(msg)) != nil {
				return
			}
			select {
			case <-killCtl:
			case <-ctx.Done():
			}
			return // the deferred CloseNow drops the control socket abruptly
		}
		for { // later control sockets stay up
			if _, _, err := ws.Read(ctx); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("GET /v1/server/accept/{conn}", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		if !f.auth(t.Context(), ws) {
			return
		}
		joined <- struct{}{}
		// The instance keeps the pipe open and silent; only the daemon can end it.
		_, _, _ = ws.Read(t.Context())
		close(pipeClosed)
	})
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	var rec pipeRec
	runClient(t, relayclient.Config{URL: "ws" + strings.TrimPrefix(hs.URL, "http"), Identity: newIdentity(t),
		Serve: rec.serve, Logger: discard()})
	waitFor(t, "the announced pipe to be joined and served", func() bool { return len(joined) == 1 && rec.live.Load() == 1 })

	close(killCtl)
	waitFor(t, "the pipe of the dead control socket to end", func() bool { return rec.live.Load() == 0 })
	waitFor(t, "the daemon to close the accept socket of the dead control socket", func() bool {
		select {
		case <-pipeClosed:
			return true
		default:
			return false
		}
	})
}
