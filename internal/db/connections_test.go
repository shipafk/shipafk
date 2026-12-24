package db

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/vault"
)

const (
	connProject = "01J00000000000000000000001"
	// connPassword has characters that a URL would encode.
	connPassword = "Zq7-hidden pass/+word"
)

type connLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *connLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *connLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type connRig struct {
	s   *Service
	log *connLog
}

func newConnRig(t *testing.T) connRig {
	t.Helper()
	data := t.TempDir()
	database, err := store.Open(filepath.Join(data, brand.DatabaseFile))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if _, err := database.Exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at)
		VALUES (?, 'one', 'one', ?, 'main', 1)`, connProject, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	ids := id.NewGenerator(clk.Now)
	secrets, err := secret.New(secret.NewFileProvider(filepath.Join(data, "master.key")))
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}
	keys, err := vault.New(database, secrets, clk, ids)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	log := &connLog{}
	s, err := New(Config{
		DB: database, Clock: clk, IDs: ids, Vault: keys,
		Features: feature.New([]string{"db"}, nil),
		Logger:   slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return connRig{s: s, log: log}
}

func connRequest(t *testing.T, params map[string]any) *rpc.Request {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return &rpc.Request{Params: raw}
}

// connParams are the params of a good create, with the given changes.
func connParams(changes map[string]any) map[string]any {
	p := map[string]any{
		"project_id": connProject, "name": "staging", "engine": "postgres", "kind": "remote",
		"host": "db.example.invalid", "port": 5432, "database": "app", "username": "app",
		"password": connPassword, "ssl_mode": "require",
	}
	for k, v := range changes {
		p[k] = v
	}
	return p
}

// noPassword fails when the answer, the error or the log holds the password.
func (r connRig) noPassword(t *testing.T, answer any, err error) {
	t.Helper()
	text := r.log.String()
	if answer != nil {
		raw, merr := json.Marshal(answer)
		if merr != nil {
			t.Fatal(merr)
		}
		text += string(raw)
	}
	if err != nil {
		text += err.Error()
	}
	for _, form := range []string{connPassword, url.QueryEscape(connPassword), url.PathEscape(connPassword)} {
		if strings.Contains(text, form) {
			t.Error("the password is in an answer, an error or the log")
		}
	}
}

func (r connRig) create(t *testing.T, changes map[string]any) Connection {
	t.Helper()
	out, err := r.s.createConnection(t.Context(), connRequest(t, connParams(changes)))
	r.noPassword(t, out, err)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return out.(connectionAnswer).Connection
}

func (r connRig) secretCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := r.s.cfg.DB.QueryRow(`SELECT COUNT(*) FROM secrets`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// saved is the password the server would use for the connection.
func (r connRig) saved(t *testing.T, connectionID string) (host string, port int, password string) {
	t.Helper()
	row, err := r.s.connectionByID(t.Context(), connectionID)
	if err != nil {
		t.Fatal(err)
	}
	c, err := r.s.conn(t.Context(), row)
	if err != nil {
		t.Fatal(err)
	}
	return c.Host, c.Port, c.Password()
}

func connCode(t *testing.T, err error, want string) {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) || e.DataCode != want {
		t.Errorf("error %v, want code %s", err, want)
	}
}

// connServer listens on the loopback address and runs serve for each connection. Without a
// serve it never answers.
func connServer(t *testing.T, serve func(net.Conn)) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var open []net.Conn
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			open = append(open, c)
			mu.Unlock()
			if serve != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer c.Close()
					serve(c)
				}()
			}
		}
	}()
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		for _, c := range open {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return l.Addr().(*net.TCPAddr).Port
}

// postgresRefuses asks for a cleartext password and refuses it with message.
func postgresRefuses(message string) func(net.Conn) {
	return func(c net.Conn) {
		var head [4]byte
		if _, err := io.ReadFull(c, head[:]); err != nil {
			return
		}
		if _, err := io.CopyN(io.Discard, c, int64(binary.BigEndian.Uint32(head[:]))-4); err != nil {
			return
		}
		if _, err := c.Write([]byte{'R', 0, 0, 0, 8, 0, 0, 0, 3}); err != nil {
			return
		}
		var answer [5]byte
		if _, err := io.ReadFull(c, answer[:]); err != nil {
			return
		}
		if _, err := io.CopyN(io.Discard, c, int64(binary.BigEndian.Uint32(answer[1:]))-4); err != nil {
			return
		}
		body := []byte("SFATAL\x00VFATAL\x00C28P01\x00M" + message + "\x00\x00")
		out := binary.BigEndian.AppendUint32([]byte{'E'}, uint32(len(body)+4))
		_, _ = c.Write(append(out, body...))
		_, _ = io.Copy(io.Discard, c)
	}
}

// mysqlPacket frames payload with its length and sequence number.
func mysqlPacket(seq byte, payload []byte) []byte {
	n := len(payload)
	return append([]byte{byte(n), byte(n >> 8), byte(n >> 16), seq}, payload...)
}

// mysqlRefuses greets as a server and refuses the sign-in with message.
func mysqlRefuses(message string) func(net.Conn) {
	return func(c net.Conn) {
		hello := []byte("\x0a8.4.0\x00")
		hello = append(hello, 1, 0, 0, 0)          // connection id
		hello = append(hello, "abcdefgh\x00"...)   // first part of the salt
		hello = append(hello, 0x00, 0x82)          // protocol 4.1, secure connection
		hello = append(hello, 0x21, 0x02, 0x00)    // character set and status
		hello = append(hello, 0x08, 0x00, 21)      // plugin authentication, salt length
		hello = append(hello, make([]byte, 10)...) // reserved
		hello = append(hello, "ijklmnopqrst\x00mysql_native_password\x00"...)
		if _, err := c.Write(mysqlPacket(0, hello)); err != nil {
			return
		}
		var head [4]byte
		if _, err := io.ReadFull(c, head[:]); err != nil {
			return
		}
		n := int64(head[0]) | int64(head[1])<<8 | int64(head[2])<<16
		if _, err := io.CopyN(io.Discard, c, n); err != nil {
			return
		}
		refusal := append([]byte{0xff, 0x15, 0x04}, "#28000"+message...) // error 1045
		_, _ = c.Write(mysqlPacket(2, refusal))
		_, _ = io.Copy(io.Discard, c)
	}
}

func TestF26_6_testGivesTheDriversTextWithoutThePassword(t *testing.T) {
	// A server that repeats the password and connection strings in its refusal.
	echo := " for " + connPassword + " at postgres://app:" + url.QueryEscape(connPassword) +
		"@127.0.0.1/app and app:" + connPassword + "@tcp(127.0.0.1:3306)/app"
	cases := []struct {
		name, engine string
		serve        func(net.Conn)
		want         string // part of the driver's text; "" when the host never answers
	}{
		{"postgres wrong password", "postgres", postgresRefuses("password authentication failed" + echo), "password authentication failed"},
		{"mysql wrong password", "mysql", mysqlRefuses("Access denied" + echo), "Access denied"},
		{"postgres no answer", "postgres", nil, ""},
		{"mysql no answer", "mysql", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newConnRig(t)
			port := connServer(t, tc.serve)
			c := r.create(t, map[string]any{"engine": tc.engine, "host": "127.0.0.1", "port": port, "ssl_mode": "disable"})

			start := time.Now()
			out, err := r.s.testConnection(t.Context(), connRequest(t, map[string]any{"connection_id": c.ID}))
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("the answer took %v", took)
			}
			connCode(t, err, "failed_precondition")
			r.noPassword(t, out, err)
			if err == nil {
				return
			}
			text := err.Error()
			if text == "" || !strings.Contains(text, tc.want) {
				t.Errorf("text %q does not hold %q", text, tc.want)
			}
			for _, part := range []string{"postgres://", "@tcp(", "user=", "database="} {
				if strings.Contains(text, part) {
					t.Errorf("text %q holds part of a connection string", text)
				}
			}
		})
	}
}

func TestF26_changeOfHostOrPortNeedsThePassword(t *testing.T) {
	r := newConnRig(t)
	c := r.create(t, nil)
	update := func(changes map[string]any) (any, error) {
		changes["connection_id"] = c.ID
		out, err := r.s.updateConnection(t.Context(), connRequest(t, changes))
		r.noPassword(t, out, err)
		return out, err
	}

	for _, changes := range []map[string]any{
		{"host": "attacker.example.invalid"},
		{"port": 6543},
		{"host": "attacker.example.invalid", "name": "other"},
	} {
		_, err := update(changes)
		connCode(t, err, "invalid_argument")
		if host, port, password := r.saved(t, c.ID); host != "db.example.invalid" || port != 5432 || password != connPassword {
			t.Errorf("a refused change moved the connection to %s:%d", host, port)
		}
	}

	// Without a password the old one stays, also when host and port are sent unchanged.
	if _, err := update(map[string]any{"name": "renamed", "host": "db.example.invalid", "port": 5432}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, _, password := r.saved(t, c.ID); password != connPassword {
		t.Error("a change without a password lost the saved one")
	}

	if _, err := update(map[string]any{"host": "new.example.invalid", "password": "another-one"}); err != nil {
		t.Fatalf("move: %v", err)
	}
	if host, _, password := r.saved(t, c.ID); host != "new.example.invalid" || password != "another-one" {
		t.Errorf("the connection is at %s, or does not have the new password", host)
	}
	if n := r.secretCount(t); n != 1 {
		t.Errorf("%d secrets, want 1", n)
	}
}

func TestF26_savedConnectionStartsReadOnlyAndNeverShowsThePassword(t *testing.T) {
	r := newConnRig(t)
	c := r.create(t, map[string]any{"ssl_mode": ""})
	if !c.ReadOnly || c.Kind != "remote" || c.SSLMode == nil || *c.SSLMode != "require" || c.UnlockedUntil != nil {
		t.Errorf("unexpected connection %+v", c)
	}
	out, err := r.s.listConnections(t.Context(), connRequest(t, map[string]any{"project_id": connProject}))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	r.noPassword(t, out, nil)
	if got := out.(connectionsAnswer).Connections; len(got) != 1 || got[0].ID != c.ID {
		t.Errorf("list gave %+v", got)
	}
	var scope, scopeID string
	if err := r.s.cfg.DB.QueryRow(`SELECT s.scope, s.scope_id FROM db_connections c JOIN secrets s ON s.id = c.secret_id
		WHERE c.id = ?`, c.ID).Scan(&scope, &scopeID); err != nil {
		t.Fatal(err)
	}
	if scope != "project" || scopeID != connProject {
		t.Errorf("the password has scope %s %s", scope, scopeID)
	}
}

func TestF26_saveRefusesBadValues(t *testing.T) {
	r := newConnRig(t)
	for name, changes := range map[string]map[string]any{
		"empty name":            {"name": ""},
		"long name":             {"name": strings.Repeat("n", 65)},
		"scheme":                {"host": "postgres://db.example.invalid"},
		"path":                  {"host": "db.example.invalid/app"},
		"socket path":           {"host": "/var/run/postgresql"},
		"port in the host":      {"host": "db.example.invalid:5432"},
		"user in the host":      {"host": "app@db.example.invalid"},
		"host list":             {"host": "a.example.invalid,b.example.invalid"},
		"port zero":             {"port": 0},
		"port too big":          {"port": 65536},
		"no database":           {"database": ""},
		"no user":               {"username": ""},
		"unknown ssl mode":      {"ssl_mode": "prefer"},
		"disable to the public": {"host": "8.8.8.8", "ssl_mode": "disable"},
		"local kind":            {"kind": "local"},
	} {
		out, err := r.s.createConnection(t.Context(), connRequest(t, connParams(changes)))
		if err == nil {
			t.Errorf("%s was saved", name)
			continue
		}
		connCode(t, err, "invalid_argument")
		r.noPassword(t, out, err)
	}
	if n := r.secretCount(t); n != 0 {
		t.Errorf("%d secrets left by refused saves", n)
	}

	r.create(t, map[string]any{"name": strings.Repeat("é", 64), "host": "::1", "ssl_mode": "disable"})
	r.create(t, map[string]any{"name": "lan", "host": "10.1.2.3", "ssl_mode": "disable"})
	r.create(t, map[string]any{"name": "far", "ssl_mode": "verify-full"})
}

func TestF26_nameIsUniqueInTheProject(t *testing.T) {
	r := newConnRig(t)
	r.create(t, nil)
	out, err := r.s.createConnection(t.Context(), connRequest(t, connParams(nil)))
	connCode(t, err, "conflict")
	r.noPassword(t, out, err)

	other := r.create(t, map[string]any{"name": "other"})
	out, err = r.s.updateConnection(t.Context(), connRequest(t, map[string]any{
		"connection_id": other.ID, "name": "staging", "password": connPassword,
	}))
	connCode(t, err, "conflict")
	r.noPassword(t, out, err)
	if n := r.secretCount(t); n != 2 {
		t.Errorf("%d secrets, want 2", n)
	}
}

func TestF26_disableIsCheckedAgainOnUpdateAndOnDial(t *testing.T) {
	r := newConnRig(t)
	c := r.create(t, map[string]any{"host": "8.8.8.8"})
	_, err := r.s.updateConnection(t.Context(), connRequest(t, map[string]any{"connection_id": c.ID, "ssl_mode": "disable"}))
	connCode(t, err, "invalid_argument")

	control := dialerFor(sslDisable).Control
	for _, port := range []int{5432, 3306} {
		p := strconv.Itoa(port)
		if control("tcp", net.JoinHostPort("8.8.8.8", p), nil) == nil {
			t.Error("a public address is dialled without SSL")
		}
		for _, host := range []string{"127.0.0.1", "::1", "192.168.1.9", "fd00::1"} {
			if err := control("tcp", net.JoinHostPort(host, p), nil); err != nil {
				t.Errorf("%s: %v", host, err)
			}
		}
	}
	if dialerFor(sslRequire).Control != nil {
		t.Error("require limits the address")
	}
}

func TestF26_deleteRemovesTheRowAndThePassword(t *testing.T) {
	r := newConnRig(t)
	c := r.create(t, nil)
	out, err := r.s.deleteConnection(t.Context(), connRequest(t, map[string]any{"connection_id": c.ID}))
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	r.noPassword(t, out, nil)
	if n := r.secretCount(t); n != 0 {
		t.Errorf("%d secrets left", n)
	}
	_, err = r.s.deleteConnection(t.Context(), connRequest(t, map[string]any{"connection_id": c.ID}))
	connCode(t, err, "not_found")
}

func TestF26_localConnectionsCannotBeChangedOrDeleted(t *testing.T) {
	r := newConnRig(t)
	const local = "01J00000000000000000000002"
	if _, err := r.s.cfg.DB.ExecContext(context.Background(), `INSERT INTO db_connections
		(id, project_id, name, engine, kind, created_at) VALUES (?, ?, 'main', 'postgres', 'local', 1)`,
		local, connProject); err != nil {
		t.Fatal(err)
	}
	_, err := r.s.updateConnection(t.Context(), connRequest(t, map[string]any{"connection_id": local, "name": "x"}))
	connCode(t, err, "failed_precondition")
	_, err = r.s.deleteConnection(t.Context(), connRequest(t, map[string]any{"connection_id": local}))
	connCode(t, err, "failed_precondition")
	// It has no port until it has been started.
	_, err = r.s.testConnection(t.Context(), connRequest(t, map[string]any{"connection_id": local}))
	connCode(t, err, "failed_precondition")
}

func TestF26_connectionRoles(t *testing.T) {
	for method, role := range map[string]rpc.Role{
		"db.connections.list":   rpc.RoleViewer,
		"db.connections.create": rpc.RoleMember,
		"db.connections.update": rpc.RoleMember,
		"db.connections.delete": rpc.RoleMember,
		"db.connections.test":   rpc.RoleMember,
	} {
		if info, ok := rpc.Lookup(method); !ok || info.MinRole != role {
			t.Errorf("%s needs %v, want %v", method, info.MinRole, role)
		}
	}
}
