// Package pushtest is a fake push gateway for tests (PROTOCOL.md 11.1). It builds the signed
// bytes itself, independent of the production request builder, and applies the documented
// checks in order: ts within 5 minutes, no replay of accepted signed bytes, the signature
// under the registered server key (403 for an unknown id or a bad signature). Any other rule
// break answers 400. It talks to no FCM or APNs.
package pushtest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
)

const (
	tsWindow    = 5 * time.Minute
	replayFor   = 10 * time.Minute
	maxBody     = 16 << 10
	maxSealed   = 2096
	maxCollapse = 64
	regPath     = "/v1/registrations/"
)

// Request is one request the fake received, with the status it answered.
type Request struct {
	Method string
	Path   string
	Body   []byte
	Status int
	At     time.Time // the injected clock when the request arrived
}

// Gateway is an httptest TLS server checking signatures, ts window and replays.
type Gateway struct {
	URL     string
	srv     *httptest.Server
	clk     clock.Clock
	release chan struct{}

	mu         sync.Mutex
	regs       map[string]ed25519.PublicKey
	seen       map[[32]byte]time.Time // SHA-256 of accepted signed bytes
	reqs       []Request
	nextN      int
	nextStatus int
	retryAfter time.Duration
	hang       bool
}

// New starts the fake on loopback; it is closed in t.Cleanup.
func New(t testing.TB, clk clock.Clock) *Gateway {
	g := &Gateway{clk: clk, release: make(chan struct{}), regs: map[string]ed25519.PublicKey{}, seen: map[[32]byte]time.Time{}}
	g.srv = httptest.NewUnstartedServer(http.HandlerFunc(g.serve))
	// Every httptest server shares one built-in certificate: a fresh one per fake keeps
	// RootCAs from trusting any other test server.
	g.srv.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}
	g.srv.Config.ErrorLog = log.New(io.Discard, "", 0) // aborted handshakes are expected here
	g.srv.StartTLS()
	g.URL = g.srv.URL
	t.Cleanup(g.srv.Close)
	t.Cleanup(func() { close(g.release) }) // runs first: hung handlers return before Close waits for them
	return g
}

// Register adds a registration whose pushes and deletes the server key signs.
func (g *Gateway) Register(pushRegID string, serverKey ed25519.PublicKey) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.regs[pushRegID] = serverKey
}

// Registered reports whether the registration exists (a valid DELETE removes it).
func (g *Gateway) Registered(pushRegID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.regs[pushRegID]
	return ok
}

// RootCAs trusts the fake's certificate.
func (g *Gateway) RootCAs() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(g.srv.Certificate())
	return p
}

// Client is an HTTP client trusting the fake.
func (g *Gateway) Client() *http.Client { return g.srv.Client() }

// Requests returns every request received so far.
func (g *Gateway) Requests() []Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]Request(nil), g.reqs...)
}

// RespondNext answers the next n valid POST /v1/push requests with status, and a
// Retry-After header in whole seconds when retryAfter is positive.
func (g *Gateway) RespondNext(n, status int, retryAfter time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nextN, g.nextStatus, g.retryAfter = n, status, retryAfter
}

// Hang makes every request block until the test ends.
func (g *Gateway) Hang() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hang = true
}

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request) {
	at := g.clk.Now()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	g.mu.Lock()
	hang := g.hang
	g.mu.Unlock()
	if hang {
		select {
		case <-g.release:
		case <-r.Context().Done():
		}
		return
	}
	status, retryAfter := http.StatusBadRequest, time.Duration(0)
	if err == nil {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/push":
			status, retryAfter = g.push(body, at)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, regPath):
			status = g.delete(r.URL.Path, body, at)
		default:
			status = http.StatusNotFound
		}
	}
	// Record before answering, so a test that saw the answer also sees the record.
	g.mu.Lock()
	g.reqs = append(g.reqs, Request{Method: r.Method, Path: r.URL.Path, Body: body, Status: status, At: at})
	g.mu.Unlock()
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter/time.Second)))
	}
	if status == http.StatusAccepted {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("{}"))
		return
	}
	w.WriteHeader(status)
}

func (g *Gateway) push(body []byte, at time.Time) (int, time.Duration) {
	var p struct {
		PushRegID *string `json:"push_reg_id"`
		Kind      *string `json:"kind"`
		Category  *string `json:"category"`
		Collapse  *string `json:"collapse"`
		TTL       *uint64 `json:"ttl"`
		Sealed    *string `json:"sealed"`
		TS        *uint64 `json:"ts"`
		Sig       *string `json:"sig"`
	}
	if !decode(body, &p) || p.PushRegID == nil || p.Category == nil || p.Collapse == nil || p.TTL == nil || p.TS == nil || p.Sig == nil {
		return http.StatusBadRequest, 0
	}
	kind := "alert"
	if p.Kind != nil {
		kind = *p.Kind
	}
	var sealed []byte
	switch kind {
	case "alert":
		var err error
		if p.Sealed == nil {
			return http.StatusBadRequest, 0
		}
		if sealed, err = base64.StdEncoding.DecodeString(*p.Sealed); err != nil || len(sealed) == 0 || len(sealed) > maxSealed {
			return http.StatusBadRequest, 0
		}
	case "withdraw":
		if p.Sealed != nil {
			return http.StatusBadRequest, 0
		}
	default:
		return http.StatusBadRequest, 0
	}
	if !ascii(*p.Collapse, maxCollapse) {
		return http.StatusBadRequest, 0
	}
	sig, err := base64.StdEncoding.DecodeString(*p.Sig)
	if err != nil {
		return http.StatusBadRequest, 0
	}
	signed := fields([]byte("POST /v1/push"), []byte(*p.PushRegID), []byte(kind), []byte(*p.Category),
		[]byte(*p.Collapse), u64(*p.TTL), sealed, u64(*p.TS))
	g.mu.Lock()
	defer g.mu.Unlock()
	if s := g.checkLocked(*p.PushRegID, signed, sig, *p.TS, at); s != 0 {
		return s, 0
	}
	if g.nextN > 0 {
		g.nextN--
		return g.nextStatus, g.retryAfter
	}
	g.seen[sha256.Sum256(signed)] = at
	return http.StatusAccepted, 0
}

// delete handles DELETE /v1/registrations/{id}. The fake holds no device keys, so a valid
// by=device request still gets 403.
func (g *Gateway) delete(path string, body []byte, at time.Time) int {
	var p struct {
		By  *string `json:"by"`
		TS  *uint64 `json:"ts"`
		Sig *string `json:"sig"`
	}
	if !decode(body, &p) || p.By == nil || p.TS == nil || p.Sig == nil || (*p.By != "server" && *p.By != "device") {
		return http.StatusBadRequest
	}
	sig, err := base64.StdEncoding.DecodeString(*p.Sig)
	if err != nil {
		return http.StatusBadRequest
	}
	id := strings.TrimPrefix(path, regPath)
	signed := fields([]byte("DELETE "+path), []byte(*p.By), u64(*p.TS))
	g.mu.Lock()
	defer g.mu.Unlock()
	if *p.By != "server" {
		if s := g.checkLocked("", signed, sig, *p.TS, at); s != 0 {
			return s
		}
		return http.StatusForbidden
	}
	if s := g.checkLocked(id, signed, sig, *p.TS, at); s != 0 {
		return s
	}
	delete(g.regs, id)
	g.seen[sha256.Sum256(signed)] = at
	return http.StatusNoContent
}

// checkLocked applies the 11.1 checks in order and returns 0 when all pass.
func (g *Gateway) checkLocked(regID string, signed, sig []byte, ts uint64, at time.Time) int {
	if d := at.UnixMilli() - int64(ts); ts > 1<<62 || d > tsWindow.Milliseconds() || d < -tsWindow.Milliseconds() {
		return http.StatusBadRequest
	}
	if t, ok := g.seen[sha256.Sum256(signed)]; ok && at.Sub(t) < replayFor {
		return http.StatusBadRequest
	}
	k, ok := g.regs[regID]
	if !ok || !ed25519.Verify(k, signed, sig) {
		return http.StatusForbidden
	}
	return 0
}

// decode reads exactly one JSON object with no unknown members.
func decode(body []byte, v any) bool {
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

func fields(fs ...[]byte) []byte {
	b := []byte("push/1\x00")
	for _, f := range fs {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

func ascii(s string, maxLen int) bool {
	if len(s) > maxLen {
		return false
	}
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// selfSigned is a P-256 certificate for the loopback addresses, valid for an hour around the
// real clock (TLS verification does not use the injected clock).
func selfSigned(t testing.TB) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(now.UnixNano()),
		Subject:               pkix.Name{CommonName: "push gateway fake"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
