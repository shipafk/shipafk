package hosted_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/pairing"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
)

const m32s5Wait = 10 * time.Second

var m32s5Start = time.UnixMilli(1765000000000).UTC()

// ---- a fake control plane ----

type m32s5Control struct {
	mu     sync.Mutex
	srv    *httptest.Server
	script []int // status of each request in turn; after the last one, 200. 0 drops the connection
	bodies [][]byte
	paths  []string
}

func m32s5NewControl(t *testing.T, tls bool, script ...int) *m32s5Control {
	t.Helper()
	c := &m32s5Control{script: script}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		status := http.StatusOK
		if n := len(c.bodies); n < len(c.script) {
			status = c.script[n]
		}
		c.bodies = append(c.bodies, b)
		c.paths = append(c.paths, r.Method+" "+r.URL.Path)
		c.mu.Unlock()
		if status == 0 {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte("{}"))
	})
	if tls {
		c.srv = httptest.NewTLSServer(h)
	} else {
		c.srv = httptest.NewServer(h)
	}
	t.Cleanup(c.srv.Close)
	return c
}

func (c *m32s5Control) requests() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies)
}

type m32s5Body struct {
	Token         string `json:"token"`
	ServerID      string `json:"server_id"`
	ServerSignKey string `json:"server_sign_key"`
	NoiseKey      string `json:"server_noise_key"`
	Pairing       struct {
		URI       string `json:"uri"`
		ExpiresAt int64  `json:"expires_at"`
	} `json:"pairing"`
}

// body decodes request i and refuses a member the contract does not name.
func (c *m32s5Control) body(t *testing.T, i int) m32s5Body {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if i >= len(c.bodies) {
		t.Fatalf("%d requests, want at least %d", len(c.bodies), i+1)
	}
	var b m32s5Body
	d := json.NewDecoder(bytes.NewReader(c.bodies[i]))
	d.DisallowUnknownFields()
	if err := d.Decode(&b); err != nil {
		t.Fatalf("request %d is not the body of the contract (%T)", i, err)
	}
	return b
}

func m32s5Token(t *testing.T, sec *testkit.Secrets) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return sec.Add(t, "bootstrap token", base64.RawURLEncoding.EncodeToString(b))
}

// m32s5Credentials goes through the environment, the only way to make Credentials.
func m32s5Credentials(t *testing.T, token, controlURL string) *hosted.Credentials {
	t.Helper()
	t.Setenv(hosted.EnvBootstrapToken, token)
	t.Setenv(hosted.EnvControlURL, controlURL)
	c, ok := hosted.TakeEnv()
	if !ok {
		t.Fatal("TakeEnv found no credentials")
	}
	return c
}

// ---- the parts below the daemon ----

// m32s5Clock lets every wait pass at once and records it.
type m32s5Clock struct {
	*clock.Fake
	mu    sync.Mutex
	waits []time.Duration
}

func (c *m32s5Clock) After(d time.Duration) <-chan time.Time {
	ch := c.Fake.After(d)
	c.mu.Lock()
	c.waits = append(c.waits, d)
	c.mu.Unlock()
	c.Fake.Advance(d)
	return ch
}

type m32s5Env struct {
	t       *testing.T
	db      *sql.DB
	srv     *identity.Server
	clk     *m32s5Clock
	ids     *id.Generator
	invites *invite.Service
	members *member.Service
	secrets *testkit.Secrets
	logs    *testkit.Capture
}

func m32s5NewEnv(t *testing.T) *m32s5Env {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	e := &m32s5Env{t: t, db: db, srv: srv, clk: &m32s5Clock{Fake: clock.NewFake(m32s5Start)}, secrets: testkit.NewSecrets()}
	e.logs = e.secrets.NewCapture()
	e.ids = id.NewGenerator(e.clk.Now)
	e.invites = invite.New(invite.Config{DB: db, Clock: e.clk, Logger: e.logs.Logger()})
	e.members = member.New(member.Config{DB: db, Server: srv, Clock: e.clk, Logger: e.logs.Logger(),
		Invites: e.invites, Audit: audit.New(db, e.clk)})
	t.Cleanup(func() {
		e.logs.AssertNoSecrets(t)
		db.Close()
	})
	return e
}

func (e *m32s5Env) config(c *m32s5Control) hosted.BootstrapConfig {
	return hosted.BootstrapConfig{
		DB: e.db, Server: e.srv, Invites: e.invites, Devices: e.members, Clock: e.clk, Logger: e.logs.Logger(),
		Transport: c.srv.Client().Transport,
		Link: func(token string) (string, error) {
			e.secrets.Add(e.t, "pairing token", token)
			return member.PairingURI(token, e.srv.NoisePublic(), e.srv.SignPublic(), "workspace",
				[]string{"wss://relay.example.invalid"}, "")
		},
	}
}

// start is one daemon start: prepare, then send when there is something to send.
func (e *m32s5Env) start(c *m32s5Control, token string) (sent bool, err error) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), m32s5Wait)
	defer cancel()
	call, err := hosted.Prepare(ctx, e.config(c), m32s5Credentials(e.t, token, c.srv.URL))
	if err == nil && call != nil {
		sent, err = true, call.Send(ctx)
	}
	if err != nil && strings.Contains(err.Error(), token) {
		e.t.Error("an error holds the bootstrap token")
	}
	return sent, err
}

func (e *m32s5Env) meta(key string) string {
	e.t.Helper()
	var v string
	err := e.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		e.t.Fatal(err)
	}
	return v
}

func (e *m32s5Env) member(role string) string {
	e.t.Helper()
	mid := e.ids.ULID()
	if _, err := e.db.Exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, ?, ?, ?)`,
		mid, role, role, m32s5Start.UnixMilli()); err != nil {
		e.t.Fatal(err)
	}
	return mid
}

func (e *m32s5Env) device(memberID string) string {
	e.t.Helper()
	did := e.ids.ULID()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
		VALUES (?, ?, 'phone', 'ios', ?, x'00', x'00', ?)`, did, memberID, key, m32s5Start.UnixMilli()); err != nil {
		e.t.Fatal(err)
	}
	return did
}

func (e *m32s5Env) revoked(deviceID string) bool {
	e.t.Helper()
	var r bool
	if err := e.db.QueryRow(`SELECT revoked_at IS NOT NULL FROM devices WHERE id = ?`, deviceID).Scan(&r); err != nil {
		e.t.Fatal(err)
	}
	return r
}

type m32s5Invite struct {
	kind, member string
	expires      int64
}

func (e *m32s5Env) openInvites() []m32s5Invite {
	e.t.Helper()
	list, err := e.invites.List(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	var out []m32s5Invite
	for _, in := range list {
		if in.UsedAt.IsZero() {
			out = append(out, m32s5Invite{string(in.Kind), in.MemberID, in.ExpiresAt.UnixMilli()})
		}
	}
	return out
}

func TestF32_firstContactSendsTheKeysAndAOneHourOwnerLinkOnce(t *testing.T) {
	e, c := m32s5NewEnv(t), m32s5NewControl(t, true)
	token := m32s5Token(t, e.secrets)
	if sent, err := e.start(c, token); !sent || err != nil {
		t.Fatalf("first start: sent %v, err %v", sent, err)
	}
	b := c.body(t, 0)
	if c.paths[0] != "POST /v1/bootstrap" {
		t.Errorf("request %q, want POST /v1/bootstrap", c.paths[0])
	}
	if b.Token != token {
		t.Error("the token was not sent unchanged")
	}
	if b.ServerID != e.srv.ID() || b.ServerSignKey != base64.StdEncoding.EncodeToString(e.srv.SignPublic()) ||
		b.NoiseKey != base64.StdEncoding.EncodeToString(e.srv.NoisePublic()) {
		t.Error("server_id or a public key is not this server's")
	}
	info, err := pairing.Parse(b.Pairing.URI)
	if err != nil {
		t.Fatalf("the pairing link does not parse: %v", err)
	}
	if !bytes.Equal(info.Sign, e.srv.SignPublic()) {
		t.Error("the link is not for this server")
	}
	hour := m32s5Start.Add(time.Hour).UnixMilli()
	if b.Pairing.ExpiresAt != hour {
		t.Errorf("expires_at %d, want %d", b.Pairing.ExpiresAt, hour)
	}
	if got, want := e.openInvites(), []m32s5Invite{{"owner", "", hour}}; !slices.Equal(got, want) {
		t.Errorf("invites %v, want %v", got, want)
	}
	if got := e.meta(hosted.MetaControlURL); got != c.srv.URL {
		t.Errorf("control_url %q, want %q", got, c.srv.URL)
	}
	var holds int
	if err := e.db.QueryRow(`SELECT count(*) FROM meta WHERE instr(value, ?) > 0`, token).Scan(&holds); err != nil {
		t.Fatal(err)
	}
	if holds != 0 {
		t.Error("meta holds the token itself")
	}
	// Every later start of this machine carries the same token.
	for range 3 {
		if sent, err := e.start(c, token); sent || err != nil {
			t.Fatalf("later start: sent %v, err %v", sent, err)
		}
	}
	if n := c.requests(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestF32_addressThatIsNotHTTPSIsRefused(t *testing.T) {
	e, c := m32s5NewEnv(t), m32s5NewControl(t, false)
	token := m32s5Token(t, e.secrets)
	owner := e.member("owner")
	dev := e.device(owner)
	for _, addr := range []string{c.srv.URL, "control.example.invalid", "ftp://control.example.invalid",
		"https://", "https://user@control.example.invalid", "https://control.example.invalid/path",
		"https://control.example.invalid?q=1"} {
		call, err := hosted.Prepare(context.Background(), e.config(c), m32s5Credentials(t, token, addr))
		if err == nil || call != nil {
			t.Errorf("%q: accepted", addr)
		} else if strings.Contains(err.Error(), token) {
			t.Errorf("%q: the error holds the token", addr)
		}
	}
	if c.requests() != 0 || len(e.openInvites()) != 0 || e.revoked(dev) || e.meta(hosted.MetaControlURL) != "" {
		t.Error("a refused address led to a request, an invite, a revocation or a stored address")
	}
}

func TestF32_fiveTriesWithinTwoMinutes(t *testing.T) {
	e := m32s5NewEnv(t)
	c := m32s5NewControl(t, true, 500, 0, 503, 500, 502, 200)
	if _, err := e.start(c, m32s5Token(t, e.secrets)); err == nil {
		t.Fatal("Send succeeded although every try failed")
	}
	if n := c.requests(); n != 5 {
		t.Errorf("%d requests, want 5", n)
	}
	if took := e.clk.Now().Sub(m32s5Start); len(e.clk.waits) != 4 || took+10*time.Second >= 2*time.Minute {
		t.Errorf("waits %v: the last try does not end within two minutes", e.clk.waits)
	}
	if e.meta(hosted.MetaControlURL) != "" {
		t.Error("control_url stored without success")
	}
	if len(e.openInvites()) != 1 {
		t.Error("the link may have arrived, so its invite must stay")
	}
}

func TestF32_aLaterTryCanSucceed(t *testing.T) {
	e := m32s5NewEnv(t)
	c := m32s5NewControl(t, true, 429, 500)
	if _, err := e.start(c, m32s5Token(t, e.secrets)); err != nil {
		t.Fatal(err)
	}
	if n := c.requests(); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
	first := c.body(t, 0).Pairing.URI
	if c.body(t, 2).Pairing.URI != first {
		t.Error("the tries carried different links")
	}
}

func TestF32_refusalsLeaveNoInvite(t *testing.T) {
	for name, tc := range map[string]struct {
		script []int
		tries  int
	}{
		"403":            {[]int{403}, 1},
		"400 every time": {[]int{400, 400, 400, 400, 400}, 5},
		"redirect":       {[]int{307, 307, 307, 307, 307}, 5},
	} {
		t.Run(name, func(t *testing.T) {
			e, c := m32s5NewEnv(t), m32s5NewControl(t, true, tc.script...)
			if _, err := e.start(c, m32s5Token(t, e.secrets)); err == nil {
				t.Fatal("Send succeeded")
			}
			if n := c.requests(); n != tc.tries {
				t.Errorf("%d requests, want %d", n, tc.tries)
			}
			if len(e.openInvites()) != 0 || e.meta(hosted.MetaControlURL) != "" {
				t.Error("a refused contact left an invite or an address")
			}
		})
	}
}

// B19: the token works once, so a 403 after a try without a clear answer is success.
func TestF32_forbiddenAfterAnUnclearTryIsSuccess(t *testing.T) {
	for name, first := range map[string]int{"network error": 0, "server error": 500, "other 2xx": 204} {
		t.Run(name, func(t *testing.T) {
			e, c := m32s5NewEnv(t), m32s5NewControl(t, true, first, 403)
			token := m32s5Token(t, e.secrets)
			if _, err := e.start(c, token); err != nil {
				t.Fatal(err)
			}
			if e.meta(hosted.MetaControlURL) != c.srv.URL || len(e.openInvites()) != 1 {
				t.Error("want the address stored and the delivered link kept")
			}
			if sent, _ := e.start(c, token); sent {
				t.Error("called again after success")
			}
		})
	}
}

// Every answer of the first run is lost and the owner pairs. The next start keeps that
// device, and its 403 is success.
func TestF32_lostAnswersThenRestartKeepTheNewDevice(t *testing.T) {
	e := m32s5NewEnv(t)
	c := m32s5NewControl(t, true, 0, 0, 0, 0, 0, 403)
	token := m32s5Token(t, e.secrets)
	if _, err := e.start(c, token); err == nil {
		t.Fatal("Send succeeded although every answer was lost")
	}
	dev := e.device(e.member("owner"))
	if _, err := e.start(c, token); err != nil {
		t.Fatal(err)
	}
	if e.revoked(dev) {
		t.Error("a device paired with this token's link was revoked")
	}
	if e.meta(hosted.MetaControlURL) != c.srv.URL {
		t.Error("control_url not stored")
	}
}

func TestF32_newTokenRevokesOnlyTheOwnersDevices(t *testing.T) {
	e, c := m32s5NewEnv(t), m32s5NewControl(t, true)
	first := m32s5Token(t, e.secrets)
	if _, err := e.start(c, first); err != nil {
		t.Fatal(err)
	}
	owner, other := e.member("owner"), e.member("admin")
	phone, laptop, theirs := e.device(owner), e.device(owner), e.device(other)
	if _, err := e.invites.Create(context.Background(), invite.Request{Kind: invite.KindDevice, MemberID: owner}); err != nil {
		t.Fatal(err)
	}
	if sent, _ := e.start(c, first); sent || e.revoked(phone) {
		t.Fatal("a restart with the used token did something")
	}

	e.clk.Fake.Advance(time.Minute)
	if _, err := e.start(c, m32s5Token(t, e.secrets)); err != nil {
		t.Fatal(err)
	}
	if !e.revoked(phone) || !e.revoked(laptop) {
		t.Error("a device of the owner was not revoked")
	}
	if e.revoked(theirs) {
		t.Error("another member's device was revoked")
	}
	hour := e.clk.Now().Add(time.Hour).UnixMilli()
	if c.requests() != 2 || c.body(t, 1).Pairing.ExpiresAt != hour {
		t.Error("want a second request with a new one-hour link")
	}
	// The unused first owner invite stays until it expires; the pending device invite of
	// before the reset is gone, and the new link is for the same owner.
	var devices []m32s5Invite
	for _, in := range e.openInvites() {
		if in.kind == "device" {
			devices = append(devices, in)
		}
	}
	if want := []m32s5Invite{{"device", owner, hour}}; !slices.Equal(devices, want) {
		t.Errorf("device invites %v, want %v", devices, want)
	}
}

func TestF32_aPairingResetCancelsTheInvitesOfTheOwner(t *testing.T) {
	e, c := m32s5NewEnv(t), m32s5NewControl(t, true)
	if _, err := e.start(c, m32s5Token(t, e.secrets)); err != nil {
		t.Fatal(err)
	}
	owner, admin := e.member("owner"), e.member("admin")
	create := func(r invite.Request) string {
		t.Helper()
		made, err := e.invites.Create(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		return made.ID
	}
	gone := []string{
		create(invite.Request{Kind: invite.KindMember, Role: "admin", CreatedBy: owner}),
		create(invite.Request{Kind: invite.KindDevice, MemberID: admin, CreatedBy: owner}),
		create(invite.Request{Kind: invite.KindDevice, MemberID: owner}),
	}
	kept := []string{
		create(invite.Request{Kind: invite.KindMember, Role: "member", CreatedBy: admin}),
		create(invite.Request{Kind: invite.KindDevice, MemberID: admin, CreatedBy: admin}),
	}

	e.clk.Fake.Advance(time.Minute)
	if _, err := e.start(c, m32s5Token(t, e.secrets)); err != nil {
		t.Fatal(err)
	}
	invites, err := e.invites.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]bool{}
	for _, in := range invites {
		left[in.ID] = true
	}
	for _, id := range gone {
		if left[id] {
			t.Errorf("invite %s of the owner is still open", id)
		}
	}
	for _, id := range kept {
		if !left[id] {
			t.Errorf("invite %s of another member is gone", id)
		}
	}
}

// ---- in the daemon ----

type m32s5Key struct{ key []byte }

func (k *m32s5Key) MasterKey() ([]byte, error) { return bytes.Clone(k.key), nil }

func m32s5Layout(t *testing.T) platform.Layout {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	platform.RegisterMasterKeyProvider(&m32s5Key{key})
	t.Cleanup(func() { platform.RegisterMasterKeyProvider(nil) })
	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	return platform.Layout{
		Data: dir, DB: filepath.Join(dir, brand.DatabaseFile), Run: filepath.Join(dir, "run"),
		Logs: logs, Log: filepath.Join(logs, brand.LogFile),
		Config: filepath.Join(dir, "config.json"), Keys: filepath.Join(dir, "keys"),
	}
}

func m32s5Module(t *testing.T, name string) daemon.Module {
	t.Helper()
	for _, m := range daemon.Registered() {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("the %s module is not registered", name)
	return daemon.Module{}
}

// m32s5Run starts the hosted modules and what they need, calls during while the daemon is
// up, and stops it.
func m32s5Run(t *testing.T, l platform.Layout, c *m32s5Control, during func(*sql.DB)) {
	t.Helper()
	var db *sql.DB
	ready := make(chan struct{})
	mods := []daemon.Module{
		m32s5Module(t, "hosted-env"), m32s5Module(t, "core"), m32s5Module(t, "audit"), m32s5Module(t, "member"),
		{Name: "m32s5-transport", Order: daemon.OrderHosted - 1, Init: func(d *daemon.Deps) error {
			return daemon.Provide[hosted.Transport](d, c.srv.Client().Transport)
		}},
		m32s5Module(t, "hosted"),
		{Name: "m32s5-ready", Order: 1 << 30, Init: func(d *daemon.Deps) error {
			db, _ = daemon.Lookup[*sql.DB](d)
			close(ready)
			return nil
		}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- daemon.Run(ctx, daemon.Options{Layout: l, Geteuid: func() int { return 1000 }}, mods)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the daemon did not start: %v", err)
	case <-time.After(m32s5Wait):
		t.Fatal("the daemon did not start in time")
	}
	during(db)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("daemon stop: %v", err)
		}
	case <-time.After(m32s5Wait):
		t.Fatal("the daemon did not stop in time")
	}
}

func m32s5WriteConfig(t *testing.T, l platform.Layout, isHosted bool) {
	t.Helper()
	if err := os.WriteFile(l.Config, fmt.Appendf(nil, `{"hosted": %v}`, isHosted), 0o600); err != nil {
		t.Fatal(err)
	}
}

const m32s5ChildMarker = "M32S5_PRINT_ENV"

// TestF32_childEnvironment prints its environment when it runs as the child of the test
// below, and does nothing on its own.
func TestF32_childEnvironment(t *testing.T) {
	if os.Getenv(m32s5ChildMarker) == "1" {
		fmt.Println(strings.Join(os.Environ(), "\n"))
	}
}

func TestF32_daemonCallsOnceAndHidesTheToken(t *testing.T) {
	l, c := m32s5Layout(t), m32s5NewControl(t, true)
	m32s5WriteConfig(t, l, true)
	sec := testkit.NewSecrets()
	token := m32s5Token(t, sec)
	for start := range 2 {
		// The machine keeps its environment, so each start finds the variables again.
		t.Setenv(hosted.EnvBootstrapToken, token)
		t.Setenv(hosted.EnvControlURL, c.srv.URL)
		m32s5Run(t, l, c, func(db *sql.DB) {
			for _, name := range []string{hosted.EnvBootstrapToken, hosted.EnvControlURL} {
				if _, set := os.LookupEnv(name); set {
					t.Errorf("start %d: %s is still in the environment", start, name)
				}
			}
			child := exec.Command(os.Args[0], "-test.run=^TestF32_childEnvironment$")
			child.Env = append(os.Environ(), m32s5ChildMarker+"=1")
			out, err := child.Output()
			if err != nil {
				t.Fatalf("child: %v", err)
			}
			if !bytes.Contains(out, []byte(m32s5ChildMarker)) {
				t.Fatal("the child printed no environment")
			}
			if bytes.Contains(out, []byte(token)) || bytes.Contains(out, []byte(hosted.EnvBootstrapToken)) {
				t.Errorf("start %d: a child process sees the token", start)
			}
			deadline := time.Now().Add(m32s5Wait)
			for {
				var url string
				err := db.QueryRow(`SELECT value FROM meta WHERE key = ?`, hosted.MetaControlURL).Scan(&url)
				if err == nil && url == c.srv.URL {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("start %d: control_url not stored", start)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
	if n := c.requests(); n != 1 {
		t.Errorf("%d requests over two starts, want 1", n)
	}
	log, err := os.ReadFile(l.Log)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(log, []byte(token)) {
		t.Error("the daemon log holds the token")
	}
}

func TestF32_notHostedMakesNoRequest(t *testing.T) {
	l, c := m32s5Layout(t), m32s5NewControl(t, true)
	m32s5WriteConfig(t, l, false)
	token := m32s5Token(t, testkit.NewSecrets())
	t.Setenv(hosted.EnvBootstrapToken, token)
	t.Setenv(hosted.EnvControlURL, c.srv.URL)
	m32s5Run(t, l, c, func(db *sql.DB) {
		var n int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM invites) + (SELECT count(*) FROM meta WHERE key = ?)`,
			hosted.MetaControlURL).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Error("a server that is not hosted made an invite or stored an address")
		}
	})
	// The daemon has stopped, and with it any request it had started.
	if n := c.requests(); n != 0 {
		t.Errorf("%d requests, want none", n)
	}
}

func TestF32_daemonRefusesAnHTTPAddress(t *testing.T) {
	l, c := m32s5Layout(t), m32s5NewControl(t, false)
	m32s5WriteConfig(t, l, true)
	token := m32s5Token(t, testkit.NewSecrets())
	t.Setenv(hosted.EnvBootstrapToken, token)
	t.Setenv(hosted.EnvControlURL, c.srv.URL)
	m32s5Run(t, l, c, func(*sql.DB) {})
	if n := c.requests(); n != 0 {
		t.Errorf("%d requests to an http address, want none", n)
	}
	log, err := os.ReadFile(l.Log)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(log, []byte(token)) {
		t.Error("the daemon log holds the token")
	}
}
