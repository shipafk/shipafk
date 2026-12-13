//go:build integration

// Package direct_test drives the daemon's direct listener (F-04) through the harness rig.
// Helpers only ADD to test/harness: the direct module comes from the daemon registry, and
// config.json is written by a small module that starts just before the relay module.
package direct_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/direct"
	"github.com/shipafk/shipafk/test/harness"
)

// testCA is a CA made at run time and a leaf it signed for localhost and 127.0.0.1,
// written as the tls_cert_file and tls_key_file of the daemon.
type testCA struct {
	pool              *x509.CertPool
	certFile, keyFile string
	keyPEM            string
}

func genKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newCA(t *testing.T) testCA {
	t.Helper()
	caKey, leafKey := genKey(t), genKey(t)
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "direct test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ca := testCA{
		pool:     x509.NewCertPool(),
		certFile: filepath.Join(dir, "cert.pem"),
		keyFile:  filepath.Join(dir, "key.pem"),
		keyPEM:   string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})),
	}
	ca.pool.AddCert(caCert)
	if err := os.WriteFile(ca.certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca.keyFile, []byte(ca.keyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	return ca
}

func (ca testCA) tlsConfig() map[string]any {
	return map[string]any{"tls_cert_file": ca.certFile, "tls_key_file": ca.keyFile}
}

// registered is the one daemon module at order.
func registered(t *testing.T, order int, what string) daemon.Module {
	t.Helper()
	for _, m := range daemon.Registered() {
		if m.Order == order {
			return m
		}
	}
	t.Fatalf("no daemon module registered at %s", what)
	return daemon.Module{}
}

// directModules writes cfg as config.json, provides addr (when not empty) as the listen
// address of the TLS modes, and starts the relay module (withRelay) and the direct module.
func directModules(t *testing.T, cfg map[string]any, addr string, withRelay bool) []daemon.Module {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mods := []daemon.Module{{Name: "s51-config", Order: daemon.OrderRelay - 2, Init: func(d *daemon.Deps) error {
		if err := os.WriteFile(d.Layout.Config, b, 0o600); err != nil {
			return err
		}
		if addr != "" {
			return daemon.Provide(d, direct.ListenAddr(addr))
		}
		return nil
	}}}
	// server.status (the link field the tests read) is served by the status module.
	mods = append(mods, registered(t, daemon.OrderStatus, "OrderStatus"))
	if withRelay {
		mods = append(mods, registered(t, daemon.OrderRelay, "OrderRelay"))
	}
	return append(mods, registered(t, daemon.OrderDirect, "OrderDirect (wire_direct.go)"))
}

// directServer is the listener the direct module started.
func directServer(t *testing.T, r *harness.Rig) *direct.Server {
	t.Helper()
	s, ok := daemon.Lookup[*direct.Server](r.Deps)
	if !ok || s == nil || s.Addr() == nil {
		t.Fatal("the direct module provides no started *direct.Server")
	}
	return s
}

// tlsDialer dials wss with the test CA as the only trusted root.
type tlsDialer struct{ roots *x509.CertPool }

func (d tlsDialer) Dial(ctx context.Context, url string) (*conn.Socket, conn.Link, error) {
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: d.roots, MinVersion: tls.VersionTLS12}}}
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		return nil, 0, err
	}
	return conn.NewSocket(ws), conn.LinkDirect, nil
}

// dialAs connects dev to url expecting the server keys given; a nil dialer is the
// client's plain WebSocket dial.
func dialAs(t *testing.T, r *harness.Rig, url string, d client.Dialer, dev *harness.Device, serverStatic []byte, serverID string) (*client.Client, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	c, err := client.Dial(ctx, client.Config{
		URL: url, Static: dev.Key, ServerStatic: serverStatic, ServerID: serverID, DeviceID: dev.DeviceID,
		AppVersion: "1.0.0", Dialer: d, Logger: r.Logs.Logger(),
	})
	if err == nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

// statusLink is server.status.link on c.
func statusLink(t *testing.T, c *client.Client) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := c.Call(ctx, "server.status", map[string]any{}, nil)
	if err != nil {
		t.Fatalf("server.status: %v", err)
	}
	var st struct {
		Link string `json:"link"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("server.status result: %v", err)
	}
	return st.Link
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
