package pushtest_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/push/pushtest"
)

// S41: the fake gateway enforces PROTOCOL.md 11.1 against the committed push.json
// requests (independent of the production builder): signature under the registered
// server key, 403 for unknown ids and bad signatures, ts within 5 minutes, replay of
// accepted signed bytes, 429 with Retry-After on demand, DELETE with by=server.

type vec struct {
	Name             string `json:"name"`
	Endpoint         string `json:"endpoint"`
	ServerSignPublic string `json:"server_sign_public"`
	PushRegID        string `json:"push_reg_id"`
	TS               int64  `json:"ts"`
	Request          string `json:"request"`
}

func vectors(t *testing.T) map[string]vec {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "protocol", "vectors", "push.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Vectors []vec }
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	m := map[string]vec{}
	for _, v := range f.Vectors {
		m[v.Name] = v
	}
	return m
}

func key(t *testing.T, v vec) ed25519.PublicKey {
	b, err := hex.DecodeString(v.ServerSignPublic)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// send posts body to the vector's endpoint and returns the status and response.
func send(t *testing.T, g *pushtest.Gateway, endpoint string, body []byte) *http.Response {
	t.Helper()
	method, path, _ := strings.Cut(endpoint, " ")
	req, err := http.NewRequest(method, g.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.Client().Do(req)
	if err != nil {
		t.Fatalf("%s: %v", endpoint, err)
	}
	_ = resp.Body.Close()
	return resp
}

func gatewayAt(t *testing.T, ms int64, d time.Duration) (*pushtest.Gateway, *clock.Fake) {
	clk := clock.NewFake(time.UnixMilli(ms).Add(d))
	return pushtest.New(t, clk), clk
}

func TestF08_A3_fakeGatewayAcceptsVectorPushAndRecordsBody(t *testing.T) {
	for _, name := range []string{"push_alert", "push_withdraw"} {
		v := vectors(t)[name]
		g, _ := gatewayAt(t, v.TS, 0)
		g.Register(v.PushRegID, key(t, v))
		if s := send(t, g, v.Endpoint, []byte(v.Request)).StatusCode; s != http.StatusAccepted {
			t.Fatalf("%s: valid vector answered %d, want 202", name, s)
		}
		rs := g.Requests()
		if len(rs) != 1 || rs[0].Path != "/v1/push" || rs[0].Status != http.StatusAccepted || !bytes.Equal(rs[0].Body, []byte(v.Request)) {
			t.Errorf("%s: recorded %+v, want the body and 202", name, len(rs))
		}
		// Replay of accepted signed bytes.
		if s := send(t, g, v.Endpoint, []byte(v.Request)).StatusCode; s != http.StatusBadRequest {
			t.Errorf("%s: replay answered %d, want 400", name, s)
		}
	}
}

func TestF08_A3_fakeGatewayRejectsUnknownIDAndBadSignatureWith403(t *testing.T) {
	v := vectors(t)["push_alert"]
	g, _ := gatewayAt(t, v.TS, 0)
	if s := send(t, g, v.Endpoint, []byte(v.Request)).StatusCode; s != http.StatusForbidden {
		t.Errorf("unknown push_reg_id answered %d, want 403", s)
	}
	other := vectors(t)["push_withdraw"]
	g.Register(v.PushRegID, key(t, other)) // another server's key
	if s := send(t, g, v.Endpoint, []byte(v.Request)).StatusCode; s != http.StatusForbidden {
		t.Errorf("signature under another key answered %d, want 403", s)
	}
	g2, _ := gatewayAt(t, v.TS, 0)
	g2.Register(v.PushRegID, key(t, v))
	var m map[string]any
	_ = json.Unmarshal([]byte(v.Request), &m)
	m["category"] = "finished" // the signature no longer covers the body
	tampered, _ := json.Marshal(m)
	if s := send(t, g2, v.Endpoint, tampered).StatusCode; s != http.StatusForbidden {
		t.Errorf("tampered body answered %d, want 403", s)
	}
}

func TestF08_A4_fakeGatewayTSWindowAnd429RetryAfter(t *testing.T) {
	v := vectors(t)["push_alert"]
	for d, want := range map[time.Duration]int{4 * time.Minute: 202, -4 * time.Minute: 202, 6 * time.Minute: 400, -6 * time.Minute: 400} {
		g, _ := gatewayAt(t, v.TS, d)
		g.Register(v.PushRegID, key(t, v))
		if s := send(t, g, v.Endpoint, []byte(v.Request)).StatusCode; s != want {
			t.Errorf("gateway clock ts%+v answered %d, want %d", d, s, want)
		}
	}
	g, _ := gatewayAt(t, v.TS, 0)
	g.Register(v.PushRegID, key(t, v))
	g.RespondNext(1, http.StatusTooManyRequests, 30*time.Second)
	resp := send(t, g, v.Endpoint, []byte(v.Request))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("answered %d, want 429", resp.StatusCode)
	}
	if ra, _ := strconv.Atoi(resp.Header.Get("Retry-After")); ra != 30 {
		t.Errorf("Retry-After %q, want 30", resp.Header.Get("Retry-After"))
	}
	if rs := g.Requests(); len(rs) != 1 || rs[0].Status != http.StatusTooManyRequests {
		t.Error("the 429 was not recorded")
	}
}

func TestF08_B_fakeGatewayDeleteByServer(t *testing.T) {
	v := vectors(t)["delete_by_server"]
	g, _ := gatewayAt(t, v.TS, 0)
	if s := send(t, g, v.Endpoint, []byte(v.Request)).StatusCode; s != http.StatusForbidden {
		t.Errorf("delete of an unknown id answered %d, want 403", s)
	}
	g.Register(v.PushRegID, key(t, v))
	wrongPath := "DELETE /v1/registrations/pr_01J0000000000000000000000H"
	g.Register("pr_01J0000000000000000000000H", key(t, v))
	if s := send(t, g, wrongPath, []byte(v.Request)).StatusCode; s != http.StatusForbidden {
		t.Errorf("signature for another id answered %d, want 403", s)
	}
	if s := send(t, g, v.Endpoint, []byte(v.Request)).StatusCode; s != http.StatusNoContent {
		t.Fatalf("valid delete answered %d, want 204", s)
	}
	if g.Registered(v.PushRegID) || !g.Registered("pr_01J0000000000000000000000H") {
		t.Error("delete removed the wrong registration")
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(v.Request), &m)
	m["by"] = "someone"
	b, _ := json.Marshal(m)
	if s := send(t, g, wrongPath, b).StatusCode; s != http.StatusBadRequest {
		t.Errorf("unknown by answered %d, want 400", s)
	}
}
