package invite

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

var (
	start    = time.UnixMilli(1765000000000).UTC()
	b32      = base32.StdEncoding.WithPadding(base32.NoPadding)
	serverID = "srv_" + strings.Repeat("a", 26)
)

type env struct {
	t       *testing.T
	path    string
	db      *sql.DB
	clk     *clock.Fake
	ids     *id.Generator
	secrets *testkit.Secrets
	logs    *testkit.Capture
	svc     *Service
}

// newEnv opens a temp store and a Service on a fake clock. At cleanup it checks that no
// registered secret (tokens, secrets, hashes) reached the log.
func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, path: filepath.Join(t.TempDir(), "state.db"), clk: clock.NewFake(start), secrets: testkit.NewSecrets()}
	e.ids = id.NewGenerator(e.clk.Now)
	e.logs = e.secrets.NewCapture()
	e.open()
	t.Cleanup(func() {
		e.logs.AssertNoSecrets(t)
		e.db.Close()
	})
	return e
}

func (e *env) open() {
	e.t.Helper()
	db, err := store.Open(e.path)
	if err != nil {
		e.t.Fatalf("store.Open: %v", err)
	}
	e.db = db
	e.svc = New(Config{DB: db, Clock: e.clk, Logger: e.logs.Logger()})
}

// restart closes the database and opens a new store and Service on the same file.
func (e *env) restart() {
	e.t.Helper()
	if err := e.db.Close(); err != nil {
		e.t.Fatalf("close: %v", err)
	}
	e.open()
}

// create makes an invite and registers its token, secret and hash as secrets.
func (e *env) create(r Request) Created {
	e.t.Helper()
	c, err := e.svc.Create(context.Background(), r)
	if err != nil {
		e.t.Fatalf("Create(%s): %v", r.Kind, err)
	}
	e.register(c.Token)
	return c
}

func (e *env) register(token string) {
	e.t.Helper()
	e.secrets.Add(e.t, "pair token", token)
	_, sec, ok := strings.Cut(token, ".")
	if !ok || len(sec) != 26 {
		e.t.Fatalf("Create returned a token that is not <invite_id>.<26-char secret> (length %d)", len(token))
	}
	e.secrets.Add(e.t, "pair secret", sec)
	if raw, err := b32.DecodeString(strings.ToUpper(sec)); err == nil {
		e.secrets.Add(e.t, "pair secret hash", hex.EncodeToString(sha256Sum(raw)))
	}
}

func (e *env) owner() Created { e.t.Helper(); return e.create(Request{Kind: KindOwner}) }

// wrongToken returns a well-formed token for the same invite with another secret.
func wrongToken(t *testing.T, token string) string {
	t.Helper()
	inv, right, _ := strings.Cut(token, ".")
	for {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		s := strings.ToLower(b32.EncodeToString(b[:]))
		if s != right {
			return inv + "." + s
		}
	}
}

func inviteID(token string) string { id, _, _ := strings.Cut(token, "."); return id }

type row struct {
	kind                      string
	role, memberID, createdBy sql.NullString
	projectIDs                string
	hash                      []byte
	failed                    int
	expiresAt                 int64
	usedAt                    sql.NullInt64
}

func (e *env) row(inviteID string) row {
	e.t.Helper()
	var r row
	err := e.db.QueryRow(`SELECT kind, role, member_id, project_ids, created_by, token_hash, failed, expires_at, used_at
		FROM invites WHERE id = ?`, inviteID).Scan(&r.kind, &r.role, &r.memberID, &r.projectIDs, &r.createdBy,
		&r.hash, &r.failed, &r.expiresAt, &r.usedAt)
	if err != nil {
		e.t.Fatalf("read invite row: %v", err)
	}
	return r
}

func (e *env) count(table string) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		e.t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func (e *env) addMember(role string, removed bool) string {
	e.t.Helper()
	mid := e.ids.ULID()
	var rem any
	if removed {
		rem = start.UnixMilli()
	}
	if _, err := e.db.Exec(`INSERT INTO members (id, display_name, role, created_at, removed_at) VALUES (?, ?, ?, ?, ?)`,
		mid, "Member "+mid[20:], role, start.UnixMilli(), rem); err != nil {
		e.t.Fatalf("insert member: %v", err)
	}
	return mid
}

func (e *env) addDevice(memberID string, revoked bool) {
	e.t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		e.t.Fatal(err)
	}
	var rev any
	if revoked {
		rev = start.UnixMilli()
	}
	if _, err := e.db.Exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at, revoked_at)
		VALUES (?, ?, 'phone', 'ios', ?, x'00', x'00', ?, ?)`, e.ids.ULID(), memberID, key, start.UnixMilli(), rev); err != nil {
		e.t.Fatalf("insert device: %v", err)
	}
}

type noDevices struct{}

func (noDevices) LookupNoiseKey(context.Context, []byte) (noise.Device, bool, error) {
	return noise.Device{}, false, nil
}

func keypair(t *testing.T) noise.Keypair {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}
}

// handshake runs a real pairing handshake (initiator and responder) with token and
// returns the reject code both sides agree on, or "" when the server accepted.
func (e *env) handshake(token string) noise.RejectCode {
	e.t.Helper()
	server := keypair(e.t)
	resp, err := noise.NewResponder(noise.ResponderConfig{Static: server, ServerID: serverID,
		Devices: noDevices{}, Tokens: e.svc, Clock: e.clk})
	if err != nil {
		e.t.Fatalf("NewResponder: %v", err)
	}
	ini, err := noise.NewInitiator(noise.InitiatorConfig{Static: keypair(e.t), ServerStatic: server.Public,
		ServerID: serverID, PairToken: token,
		App: noise.App{Platform: "ios", Version: "1.0.0", Protocol: noise.ProtocolVersion}})
	if err != nil {
		e.t.Fatalf("NewInitiator: %v", err)
	}
	msg1, err := ini.WriteMessage1()
	if err != nil {
		e.t.Fatalf("WriteMessage1: %v", err)
	}
	msg2, _, rerr := resp.Respond(context.Background(), msg1)
	var srv *noise.Reject
	if rerr != nil && !errors.As(rerr, &srv) {
		e.t.Fatalf("responder closed without message 2: %v", rerr)
	}
	sess, cerr := ini.ReadMessage2(msg2)
	var cli *noise.Reject
	switch {
	case srv == nil && cerr == nil && sess != nil:
		return ""
	case srv != nil && errors.As(cerr, &cli) && cli.Code == srv.Code:
		return srv.Code
	default:
		e.t.Fatalf("initiator and responder disagree: responder %v, initiator %v", rerr, cerr)
		return ""
	}
}
