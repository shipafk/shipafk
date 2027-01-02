package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/noise"
	"github.com/shipafk/shipafk/internal/version"
)

// How long shutdown waits for the registry to empty, and how often it looks.
const (
	drainTimeout = 5 * time.Second
	drainPoll    = 10 * time.Millisecond
)

func init() { Register(Module{Name: "core", Order: OrderCore, Init: initCore}) }

// initCore wires the services every feature builds on and provides them through the typed
// registry: *sql.DB (migrated), *secret.Store, *identity.Server, *feature.Set (the
// switches of config.json, read once here), *rpc.Router (hello
// registered; no proof checker, so x-proof methods fail closed until the proof module sets
// one), *conn.Registry, rpc.Notifier (the same registry) and conn.ServeConfig, which a
// listener module passes to Registry.Serve for each accepted socket. Nothing is listened
// on here. The master key comes from the OS provider only: with none, nothing starts.
func initCore(d *Deps) error {
	if d.Layout.Keys == "" || d.Layout.DB == "" {
		return errors.New("daemon: the layout names no keys directory or database")
	}
	kp, err := platform.CurrentMasterKeyProvider()
	if err != nil {
		return fmt.Errorf("daemon: master key provider: %w", err)
	}
	sec, err := secret.New(kp)
	if err != nil {
		return err
	}
	srv, err := sec.LoadOrCreate(d.Layout.Keys)
	if err != nil {
		return err
	}
	noiseKey, err := noiseKeypair(srv)
	if err != nil {
		return err
	}
	cfg, err := config.Load(d.Layout.Config)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	db, err := store.Open(d.Layout.DB)
	if err != nil {
		return err
	}
	d.OnStop(db.Close)
	if err := storeServerID(db, srv.ID()); err != nil {
		return err
	}

	clk := clock.Real{}
	devices := &deviceStore{db: db, clk: clk}
	nr, err := noise.NewResponder(noise.ResponderConfig{
		Static: noiseKey, ServerID: srv.ID(), Devices: devices, Tokens: pairTokens{d}, Clock: clk,
	})
	if err != nil {
		return err
	}
	resp, err := conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: clk, Logger: d.Log})
	if err != nil {
		return err
	}
	features := feature.New(featureNames(cfg), d.Log)
	router := rpc.NewRouter(d.Log)
	conn.RegisterHello(router, helloInfo{db: db, serverID: srv.ID(), name: serverName(db), hosted: cfg.Hosted, features: features}, clk)
	reg := conn.NewRegistry(d.Log)
	d.OnStop(func() error { closeConnections(d, reg, db, clk); return nil })

	return errors.Join(
		Provide(d, db),
		Provide(d, sec),
		Provide(d, srv),
		Provide(d, features),
		Provide(d, router),
		Provide(d, reg),
		Provide[rpc.Notifier](d, reg),
		Provide(d, conn.ServeConfig{Responder: resp, Router: router, Callers: devices, Logger: d.Log}),
	)
}

// featureNames is the features list of cfg. A server without a list has every feature on, a
// hosted one and one of the member's own alike: nobody edits config.json before the first
// use, and an update may bring new ones. A list turns on what it names and nothing else.
func featureNames(cfg config.Config) []string {
	names := cfg.FeatureNames()
	if names == nil {
		for _, k := range feature.Known() {
			names = append(names, string(k))
		}
	}
	return names
}

// keyTap is the KeyWrapper that keeps the Noise private key: identity.Server hands its
// private keys out only through Wrap, and the Noise responder needs the raw key.
type keyTap struct{ noise []byte }

func (k *keyTap) Wrap(purpose string, key []byte) ([]byte, error) {
	if purpose == identity.PurposeNoise {
		k.noise = bytes.Clone(key)
	}
	return nil, nil
}

func (*keyTap) Unwrap(string, []byte) ([]byte, error) {
	return nil, errors.New("daemon: the key tap does not unwrap")
}

func noiseKeypair(srv *identity.Server) (noise.Keypair, error) {
	var tap keyTap
	if _, _, err := srv.Wrap(&tap); err != nil {
		return noise.Keypair{}, err
	}
	return noise.Keypair{Private: tap.noise, Public: srv.NoisePublic()}, nil
}

// storeServerID keeps meta.server_id equal to the id of the server's keys, for the services
// that know the server only through the database.
func storeServerID(db *sql.DB, serverID string) error {
	if _, err := db.Exec(`INSERT INTO meta (key, value) VALUES ('server_id', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, serverID); err != nil {
		return fmt.Errorf("daemon: store the server id: %w", err)
	}
	return nil
}

// serverName is meta.server_name, else the name of the hosted workspace, else the host name,
// else the product name.
func serverName(db *sql.DB) string {
	var name string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'server_name'`).Scan(&name); err == nil && name != "" {
		return name
	}
	if name := hosted.ServerName(); name != "" {
		return name
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return brand.Name
}

// closeConnections ends every connection before the database closes: the paired ones at
// once, then it waits a bounded time for the rest (pairing connections, which only the
// listener's context can end) to leave the registry.
func closeConnections(d *Deps, reg *conn.Registry, db *sql.DB, clk clock.Clock) {
	if rows, err := db.Query(`SELECT id FROM devices`); err == nil {
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		for _, id := range ids {
			reg.CloseDevice(id)
		}
	}
	tick := clk.NewTicker(drainPoll)
	defer tick.Stop()
	deadline := clk.After(drainTimeout)
	for reg.Len() > 0 {
		select {
		case <-deadline:
			d.Log.Warn("shutdown: connections still open", "count", reg.Len())
			return
		case <-tick.C():
		}
	}
}

// deviceStore reads the devices and members tables: it is the handshake's device lookup
// and the connection server's caller lookup.
type deviceStore struct {
	db  *sql.DB
	clk clock.Clock
}

// LookupNoiseKey finds the device holding noisePublic. A device whose member was removed
// counts as revoked.
func (s *deviceStore) LookupNoiseKey(ctx context.Context, noisePublic []byte) (noise.Device, bool, error) {
	var dev noise.Device
	err := s.db.QueryRowContext(ctx, `SELECT d.id, d.revoked_at IS NOT NULL OR m.removed_at IS NOT NULL
		FROM devices d JOIN members m ON m.id = d.member_id WHERE d.noise_pubkey = ?`, noisePublic).Scan(&dev.ID, &dev.Revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return noise.Device{}, false, nil
	}
	if err != nil {
		return noise.Device{}, false, err
	}
	return dev, true, nil
}

// Caller returns the caller of an accepted device connection, or of a pairing connection
// pair.complete promotes, and sets the device's last_seen_at (PAIR-EDGES: at accept) and,
// when ctx carries the connection, its app_version as announced in the handshake. A
// device that is not in the table is an error, so its connection closes.
func (s *deviceStore) Caller(ctx context.Context, deviceID string) (rpc.Caller, error) {
	var version any
	if app, ok := conn.AppOf(ctx); ok && app.Version != "" {
		version = app.Version
	}
	var member string
	if err := s.db.QueryRowContext(ctx, `UPDATE devices SET last_seen_at = ?, app_version = coalesce(?, app_version)
		WHERE id = ? RETURNING member_id`, s.clk.Now().UnixMilli(), version, deviceID).Scan(&member); err != nil {
		return nil, err
	}
	return &caller{db: s.db, memberID: member, deviceID: deviceID}, nil
}

// caller is one device connection's principal. The router reads it on every request, so
// role, revocation and project access come from the database each time and a failed read
// leaves no role and a revoked device.
type caller struct {
	db       *sql.DB
	memberID string
	deviceID string
}

func (*caller) Pairing() bool      { return false }
func (c *caller) MemberID() string { return c.memberID }
func (c *caller) DeviceID() string { return c.deviceID }

func (c *caller) Role() rpc.Role {
	role, _ := c.state()
	return role
}

func (c *caller) Revoked() bool {
	_, revoked := c.state()
	return revoked
}

func (c *caller) state() (rpc.Role, bool) {
	var name string
	var revoked bool
	err := c.db.QueryRow(`SELECT m.role, d.revoked_at IS NOT NULL OR m.removed_at IS NOT NULL
		FROM devices d JOIN members m ON m.id = d.member_id WHERE d.id = ?`, c.deviceID).Scan(&name, &revoked)
	if err != nil {
		return 0, true
	}
	for r := rpc.RoleViewer; r <= rpc.RoleOwner; r++ {
		if r.String() == name {
			return r, revoked
		}
	}
	return 0, true
}

func (c *caller) HasProjectAccess(projectID string) bool {
	var one int
	return c.db.QueryRow(`SELECT 1 FROM project_access WHERE project_id = ? AND member_id = ?`,
		projectID, c.memberID).Scan(&one) == nil
}

// pairTokens redeems a pairing token through the noise.PairTokens service a pairing module
// provides; while none is registered every token is invalid.
type pairTokens struct{ d *Deps }

func (p pairTokens) Redeem(ctx context.Context, token string) (noise.RejectCode, error) {
	if t, ok := Lookup[noise.PairTokens](p.d); ok {
		return t.Redeem(ctx, token)
	}
	return noise.CodePairTokenInvalid, nil
}

// helloInfo answers hello: this server, the calling member and, as capabilities, the
// switches that are on.
type helloInfo struct {
	db       *sql.DB
	serverID string
	name     string
	hosted   bool
	features *feature.Set
}

func (h helloInfo) HelloInfo(ctx context.Context, c rpc.Caller) (conn.HelloInfo, error) {
	var display string
	if err := h.db.QueryRowContext(ctx, `SELECT display_name FROM members WHERE id = ?`, c.MemberID()).Scan(&display); err != nil {
		return conn.HelloInfo{}, err
	}
	return conn.HelloInfo{
		Server:       conn.HelloServer{ID: h.serverID, Name: h.name, Version: version.Version, OS: runtime.GOOS, Hosted: h.hosted},
		Member:       conn.HelloMember{ID: c.MemberID(), Role: c.Role(), DisplayName: display},
		Capabilities: h.features.Names(),
	}, nil
}
