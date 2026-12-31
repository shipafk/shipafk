package member

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

const wait = 5 * time.Second

var testApp = noise.App{Platform: "ios", Version: "1.0.0", Protocol: noise.ProtocolVersion}

// fakePush records every Delete; err is what Delete returns.
type fakePush struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (p *fakePush) Delete(_ context.Context, pushRegID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, pushRegID)
	return p.err
}

func (p *fakePush) deleted() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string{}, p.calls...)
}

// liveCaller reads revocation from the database on every call, as the daemon's does.
type liveCaller struct {
	db               *sql.DB
	member, deviceID string
	role             rpc.Role
}

func (liveCaller) Pairing() bool                { return false }
func (c liveCaller) Role() rpc.Role             { return c.role }
func (c liveCaller) MemberID() string           { return c.member }
func (c liveCaller) DeviceID() string           { return c.deviceID }
func (liveCaller) HasProjectAccess(string) bool { return false }
func (c liveCaller) Revoked() bool {
	var revoked bool
	if err := c.db.QueryRow(`SELECT revoked_at IS NOT NULL FROM devices WHERE id = ?`, c.deviceID).Scan(&revoked); err != nil {
		return true
	}
	return revoked
}

// rigDevices is the Noise device lookup and the Callers over the devices table; the next
// caller lookup of a held device id waits until the test releases it.
type rigDevices struct {
	db    *sql.DB
	mu    sync.Mutex
	holds map[string]hold
}

type hold struct{ entered, release chan struct{} }

func (d *rigDevices) LookupNoiseKey(ctx context.Context, pub []byte) (noise.Device, bool, error) {
	var dev noise.Device
	err := d.db.QueryRowContext(ctx, `SELECT id, revoked_at IS NOT NULL FROM devices WHERE noise_pubkey = ?`, pub).Scan(&dev.ID, &dev.Revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return noise.Device{}, false, nil
	}
	return dev, err == nil, err
}

func (d *rigDevices) holdNext(deviceID string) hold {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := hold{entered: make(chan struct{}), release: make(chan struct{})}
	d.holds[deviceID] = h
	return h
}

func (d *rigDevices) Caller(ctx context.Context, deviceID string) (rpc.Caller, error) {
	d.mu.Lock()
	h, ok := d.holds[deviceID]
	delete(d.holds, deviceID)
	d.mu.Unlock()
	if ok {
		close(h.entered)
		select {
		case <-h.release:
		case <-ctx.Done():
		}
	}
	var member, role string
	if err := d.db.QueryRowContext(ctx, `SELECT d.member_id, m.role FROM devices d JOIN members m ON m.id = d.member_id WHERE d.id = ?`,
		deviceID).Scan(&member, &role); err != nil {
		return nil, err
	}
	r := rpc.RoleViewer
	for x := rpc.RoleViewer; x <= rpc.RoleOwner; x++ {
		if x.String() == role {
			r = x
		}
	}
	return liveCaller{db: d.db, member: member, deviceID: deviceID, role: r}, nil
}

// rig is a member.Service over a real database and a real conn.Registry that serves
// real device connections, with an injected clock that never advances.
type rig struct {
	t        *testing.T
	ctx      context.Context
	db       *sql.DB
	clk      *clock.Fake
	ids      *id.Generator
	sec      *testkit.Secrets
	log      *testkit.Capture
	reg      *conn.Registry
	devs     *rigDevices
	push     *fakePush
	svc      *Service
	server   noise.Keypair
	serverID string
	url      string

	mu       sync.Mutex
	accepted map[string]bool // devices whose connection the registry has announced
}

func newKeypair(t *testing.T) noise.Keypair {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("X25519 key: %v", err)
	}
	return noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	srv, err := identity.Generate()
	if err != nil {
		t.Fatalf("identity.Generate: %v", err)
	}
	clk := clock.NewFake(time.Unix(1765000000, 0))
	r := &rig{t: t, db: db, clk: clk, ids: id.NewGenerator(clk.Now), sec: testkit.NewSecrets(), push: &fakePush{},
		server: newKeypair(t), serverID: srv.ID()}
	r.log = r.sec.NewCapture()
	r.sec.Add(t, "server noise private key", string(r.server.Private))
	r.devs = &rigDevices{db: db, holds: map[string]hold{}}
	r.reg = conn.NewRegistry(r.log.Logger())
	r.accepted = map[string]bool{}
	r.reg.OnConnect(func(deviceID string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.accepted[deviceID] = true
	})
	r.svc = New(Config{DB: db, Notifier: r.reg, Clock: clk, Logger: r.log.Logger(), Conns: r.reg,
		Push: func() (PushRegistrar, bool) { return r.push, true }, Audit: audit.New(db, clk)})

	nr, err := noise.NewResponder(noise.ResponderConfig{Static: r.server, ServerID: r.serverID, Devices: r.devs, Tokens: noTokens{}, Clock: clk})
	if err != nil {
		t.Fatalf("noise.NewResponder: %v", err)
	}
	resp, err := conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: clk, Logger: r.log.Logger()})
	if err != nil {
		t.Fatalf("conn.NewResponder: %v", err)
	}
	router := rpc.NewRouter(r.log.Logger())
	ctx, cancel := context.WithCancel(context.Background())
	r.ctx = ctx
	t.Cleanup(cancel)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sock, err := conn.Accept(w, req)
		if err != nil {
			return
		}
		_ = r.reg.Serve(ctx, sock, conn.LinkDirect, conn.ServeConfig{Responder: resp, Router: router, Callers: r.devs, Logger: r.log.Logger()})
	}))
	t.Cleanup(hs.Close)
	r.url = "ws" + strings.TrimPrefix(hs.URL, "http")
	return r
}

type noTokens struct{}

func (noTokens) Redeem(context.Context, string) (noise.RejectCode, error) {
	return noise.CodePairTokenInvalid, nil
}

func (r *rig) member(role, display string) string {
	r.t.Helper()
	mid := r.ids.ULID()
	if _, err := r.db.Exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, ?, ?, ?)`,
		mid, display, role, r.clk.Now().UnixMilli()); err != nil {
		r.t.Fatalf("insert member: %v", err)
	}
	return mid
}

type dev struct {
	id  string
	key noise.Keypair
}

// device adds an active device of member with its own Noise key and push registration
// pushReg ("" for none).
func (r *rig) device(member, pushReg string) dev {
	r.t.Helper()
	d := dev{id: r.ids.ULID(), key: newKeypair(r.t)}
	r.sec.Add(r.t, "device noise private key "+d.id, string(d.key.Private))
	var reg any
	if pushReg != "" {
		reg = pushReg
	}
	if _, err := r.db.Exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, push_reg_id, created_at)
		VALUES (?, ?, 'phone', 'ios', ?, x'00', x'00', ?, ?)`, d.id, member, d.key.Public, reg, r.clk.Now().UnixMilli()); err != nil {
		r.t.Fatalf("insert device: %v", err)
	}
	return d
}

// dial opens a device connection; it returns once the handshake is accepted.
func (r *rig) dial(d dev) *conn.Secure {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.ctx, wait)
	defer cancel()
	sock, err := conn.Dial(ctx, r.url, nil)
	if err != nil {
		r.t.Fatalf("dial: %v", err)
	}
	sc, err := conn.Initiate(ctx, sock, conn.LinkDirect, conn.InitiatorConfig{Noise: noise.InitiatorConfig{
		Static: d.key, ServerStatic: r.server.Public, ServerID: r.serverID, DeviceID: d.id, App: testApp,
	}})
	if err != nil {
		r.t.Fatalf("handshake of a paired device: %v", err)
	}
	r.t.Cleanup(func() { _ = sc.Close() })
	return sc
}

// online waits until n distinct devices have a registered connection. A connection is
// registered a moment before the check that closes one of a device revoked meanwhile, so
// online also waits until the registry has announced each: from then on a revoke finds it.
func (r *rig) online(n int, what string) {
	r.t.Helper()
	settled := func() bool {
		online := r.reg.Online()
		r.mu.Lock()
		defer r.mu.Unlock()
		for deviceID := range online {
			if !r.accepted[deviceID] {
				return false
			}
		}
		return len(online) == n
	}
	deadline := time.Now().Add(wait)
	for !settled() {
		if time.Now().After(deadline) {
			r.t.Fatalf("%s: %d devices online, want %d", what, r.reg.OnlineDevices(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

type msg struct {
	ID     *int64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type received struct {
	msgs      []msg
	stillOpen bool
}

// drain reads every channel-0 message of sc until it closes or d has passed.
func drain(sc *conn.Secure, d time.Duration) chan received {
	out := make(chan received, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		var got received
		for {
			pt, err := sc.ReadFrame(ctx)
			if err != nil {
				got.stillOpen = ctx.Err() != nil
				out <- got
				return
			}
			fr, err := frame.Decode(pt)
			if err != nil || fr.Type != frame.TypeData || fr.Channel != 0 {
				continue
			}
			var m msg
			if json.Unmarshal(fr.Payload, &m) == nil {
				got.msgs = append(got.msgs, m)
			}
		}
	}()
	return out
}

// drainN is drain that also ends as soon as n channel-0 messages have arrived: a test that
// counts events sent to a device it does not close first must not close the connection
// while the last event is still in flight (event delivery to admins is asynchronous).
func drainN(sc *conn.Secure, n int, d time.Duration) chan received {
	out := make(chan received, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		var got received
		for len(got.msgs) < n {
			pt, err := sc.ReadFrame(ctx)
			if err != nil {
				got.stillOpen = ctx.Err() != nil
				break
			}
			fr, err := frame.Decode(pt)
			if err != nil || fr.Type != frame.TypeData || fr.Channel != 0 {
				continue
			}
			var m msg
			if json.Unmarshal(fr.Payload, &m) == nil {
				got.msgs = append(got.msgs, m)
			}
		}
		out <- got
	}()
	return out
}

func recv[T any](t *testing.T, ch chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(wait):
		t.Fatalf("timed out after %v waiting for %s", wait, what)
		panic("unreachable")
	}
}

// revoke runs Service.Revoke and fails when it does not return: the injected clock never
// advances, so a fixed wait on it never ends.
func (r *rig) revoke(deviceID, by string) error {
	r.t.Helper()
	done := make(chan error, 1)
	go func() { done <- r.svc.Revoke(context.Background(), deviceID, by) }()
	select {
	case err := <-done:
		return err
	case <-time.After(wait):
		r.t.Fatalf("Revoke did not return within %v (a fixed wait between the event and the close?)", wait)
		return nil
	}
}

func (r *rig) revokedAt(deviceID string) sql.NullInt64 {
	r.t.Helper()
	var at sql.NullInt64
	if err := r.db.QueryRow(`SELECT revoked_at FROM devices WHERE id = ?`, deviceID).Scan(&at); err != nil && !errors.Is(err, sql.ErrNoRows) {
		r.t.Fatalf("read revoked_at: %v", err)
	}
	return at
}
