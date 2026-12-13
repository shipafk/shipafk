package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

// S45 (F-03 AC1, client side): the relay dial of the Go client, GET /v1/client/{server_id}
// (PROTOCOL.md 10.2), against a scripted loopback relay. The Noise session over the
// relay pipe runs end to end in internal/daemon/wire_relay_test.go.

const relayWait = 10 * time.Second

const pipePath = "/v1/client/srv_aaaaaaaaaaaaaaaaaaaaaaaaaa"

// scriptedRelay serves the client pipe with script and returns the pipe URL.
func scriptedRelay(t *testing.T, script func(ctx context.Context, ws *websocket.Conn)) string {
	t.Helper()
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != pipePath {
			http.NotFound(w, r)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		script(t.Context(), ws)
	}))
	t.Cleanup(hs.Close)
	return "ws" + strings.TrimPrefix(hs.URL, "http") + pipePath
}

func status(ctx context.Context, ws *websocket.Conn, s string) error {
	return ws.Write(ctx, websocket.MessageText, []byte(`{"status":"`+s+`"}`))
}

type dialResult struct {
	sock *conn.Socket
	link conn.Link
	err  error
}

func relayDial(url string) <-chan dialResult {
	out := make(chan dialResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), relayWait)
		defer cancel()
		s, l, err := client.RelayDialer{}.Dial(ctx, url)
		out <- dialResult{s, l, err}
	}()
	return out
}

func mustResult(t *testing.T, ch <-chan dialResult) dialResult {
	t.Helper()
	select {
	case r := <-ch:
		if r.sock != nil {
			t.Cleanup(func() { _ = r.sock.Close() })
		}
		return r
	case <-time.After(relayWait + time.Second):
		t.Fatal("relay dial never returned")
		return dialResult{}
	}
}

// The dial returns only after waiting and then connected, with the relay link.
func TestF03_A1_relayDialWaitsForWaitingThenConnected(t *testing.T) {
	release := make(chan struct{})
	url := scriptedRelay(t, func(ctx context.Context, ws *websocket.Conn) {
		if status(ctx, ws, "waiting") != nil {
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
			return
		}
		if status(ctx, ws, "connected") != nil {
			return
		}
		_, _, _ = ws.Read(ctx)
	})
	ch := relayDial(url)
	select {
	case r := <-ch:
		t.Fatalf("relay dial returned before connected (err %v)", r.err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	r := mustResult(t, ch)
	if r.err != nil {
		t.Fatalf("relay dial after connected: %v", r.err)
	}
	if r.link != conn.LinkRelay {
		t.Fatalf("link = %v, want conn.LinkRelay", r.link)
	}
}

// connected may carry "throttled":true (RELAY-FAIRUSE); unknown members are ignored
// (PROTOCOL.md section 7): the dial still succeeds.
func TestF03_A1_relayDialAcceptsAdditiveStatusMembers(t *testing.T) {
	url := scriptedRelay(t, func(ctx context.Context, ws *websocket.Conn) {
		_ = ws.Write(ctx, websocket.MessageText, []byte(`{"status":"waiting","x":1}`))
		_ = ws.Write(ctx, websocket.MessageText, []byte(`{"status":"connected","throttled":true}`))
		_, _, _ = ws.Read(ctx)
	})
	if r := mustResult(t, relayDial(url)); r.err != nil || r.link != conn.LinkRelay {
		t.Fatalf("relay dial: link %v, err %v; want LinkRelay, nil", r.link, r.err)
	}
}

// Close codes of PROTOCOL.md 10.2 map to typed errors, before or after waiting.
func TestF03_A1_relayDialMapsCloseCodesToTypedErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		waiting bool
		code    websocket.StatusCode
		want    error
	}{
		{"4404 at once", false, 4404, client.ErrServerOffline},
		{"4404 after waiting (daemon never accepted)", true, 4404, client.ErrServerOffline},
		{"4429", false, 4429, client.ErrRateLimited},
		{"4403", false, 4403, client.ErrFairUse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := scriptedRelay(t, func(ctx context.Context, ws *websocket.Conn) {
				if tc.waiting && status(ctx, ws, "waiting") != nil {
					return
				}
				_ = ws.Close(tc.code, "closed")
			})
			r := mustResult(t, relayDial(url))
			if !errors.Is(r.err, tc.want) {
				t.Fatalf("err = %v, want %v", r.err, tc.want)
			}
		})
	}
}

// D-55: the relay closes a 17th waiting client with 1013; the dial fails (retry or
// "Server offline"), never as rate limited or fair use, and never hangs.
func TestF03_A1_relayDialTryAgainLaterFails(t *testing.T) {
	url := scriptedRelay(t, func(_ context.Context, ws *websocket.Conn) {
		_ = ws.Close(websocket.StatusTryAgainLater, "too many waiting clients")
	})
	r := mustResult(t, relayDial(url))
	if r.err == nil || errors.Is(r.err, client.ErrRateLimited) || errors.Is(r.err, client.ErrFairUse) {
		t.Fatalf("err = %v, want a failure that is neither ErrRateLimited nor ErrFairUse", r.err)
	}
}

// ws:// is for loopback only: a loopback relay is dialed, a non-loopback ws:// URL is
// refused at once, without waiting on the network.
func TestF03_A1_relayDialPlainWsOnlyToLoopback(t *testing.T) {
	url := scriptedRelay(t, func(ctx context.Context, ws *websocket.Conn) {
		_ = status(ctx, ws, "waiting")
		_ = status(ctx, ws, "connected")
		_, _, _ = ws.Read(ctx)
	})
	if r := mustResult(t, relayDial(url)); r.err != nil {
		t.Fatalf("loopback ws:// relay dial: %v", r.err)
	}
	start := time.Now()
	r := mustResult(t, relayDial("ws://192.0.2.1:9"+pipePath))
	if r.err == nil || errors.Is(r.err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("non-loopback ws:// dial: err %v after %v; want an immediate refusal", r.err, time.Since(start))
	}
}

// wss:// uses the standard certificate checks: an untrusted relay certificate fails the
// dial and the relay never sees the request.
func TestF03_A1_relayDialUntrustedCertificateFails(t *testing.T) {
	var reached atomic.Int32
	hs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		http.Error(w, "no", http.StatusServiceUnavailable)
	}))
	t.Cleanup(hs.Close)
	hs.Config.ErrorLog = nil
	r := mustResult(t, relayDial("wss"+strings.TrimPrefix(hs.URL, "https")+pipePath))
	if r.err == nil || reached.Load() != 0 {
		t.Fatalf("untrusted wss:// relay: err %v, requests reached %d; want a failure and 0", r.err, reached.Load())
	}
}
