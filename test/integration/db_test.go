//go:build db

package integration_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/proof"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// The database methods of the real daemon against a real PostgreSQL and MySQL in containers.
// It needs a container program on PATH and runs with the build tag db. A session starts
// against a stub of the agent's program, which writes down the variables it was given.
//
// This file stands alone under its tag, so its helpers do not use those of other tags.

const (
	m26s9PostgresImage = "postgres:19.0"
	m26s9MySQLImage    = "mysql:9.7.4.1"

	m26s9CallWait  = time.Minute
	m26s9ReadyWait = 6 * time.Minute // the first initialisation of a volume is slow
	m26s9PullWait  = 10 * time.Minute
)

type m26s9TB struct {
	testing.TB
	dir string
}

func (b m26s9TB) TempDir() string { return b.dir }

func m26s9Run(t *testing.T, dir string, wait time.Duration, program string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v: %s", program, args[0], err, out)
	}
}

func m26s9Module(t *testing.T, order int) daemon.Module {
	t.Helper()
	for _, m := range daemon.Registered() {
		if m.Order == order {
			return m
		}
	}
	t.Fatalf("no daemon module registered at order %d", order)
	return daemon.Module{}
}

// m26s9Agent is the program name of the bundled agent.
func m26s9Agent(t *testing.T) string {
	t.Helper()
	for _, m := range integration.Load(integrations.FS, "", nil) {
		if m.Category == "agent" && len(m.Detect.Command) > 0 {
			return m.Detect.Command[0]
		}
	}
	t.Fatal("no bundled manifest of an agent")
	return ""
}

// m26s9Stub writes the agent's program. A session of it writes the two database variables
// to out and then waits.
func m26s9Stub(t *testing.T, dir, name, out string) {
	t.Helper()
	file, body := name, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"--version) echo 99.0.0 ;;\n"+
		"auth) echo '{\"email\":\"owner@example.com\"}' ;;\n"+
		"*) printf '%s\\n%s\\n' \"$DATABASE_URL\" \"$MYSQL_URL\" > '"+out+".part'\n"+
		"mv '"+out+".part' '"+out+"'\n"+
		"exec cat >/dev/null ;;\n"+
		"esac\n"
	if runtime.GOOS == "windows" {
		file, body = name+".cmd", "@echo off\r\n"+
			"if \"%1\"==\"--version\" (echo 99.0.0& exit /b 0)\r\n"+
			"if \"%1\"==\"auth\" (echo {\"email\":\"owner@example.com\"}& exit /b 0)\r\n"+
			"(echo %DATABASE_URL%& echo %MYSQL_URL%)> \""+out+".part\"\r\n"+
			"move /y \""+out+".part\" \""+out+"\" >nul\r\n"+
			":read\r\n"+
			"set /p line=\r\n"+
			"goto read\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// m26s9Call calls a method and returns the result, or the code of a refusal.
func m26s9Call(t *testing.T, c *client.Client, method string, params any, proven json.RawMessage) (json.RawMessage, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), m26s9CallWait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, proven)
	var refused *client.CallError
	if errors.As(err, &refused) {
		return nil, refused.DataCode
	}
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return raw, ""
}

func m26s9OK(t *testing.T, c *client.Client, method string, params, into any) json.RawMessage {
	t.Helper()
	raw, code := m26s9Call(t, c, method, params, nil)
	if code != "" {
		t.Fatalf("%s: refused with %q", method, code)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
	return raw
}

// m26s9Proof signs a fresh challenge for params and method with the proof key of d.
func m26s9Proof(t *testing.T, d *harness.Device, method string, params json.RawMessage) json.RawMessage {
	t.Helper()
	var challenge struct {
		Nonce string `json:"nonce"`
	}
	m26s9OK(t, d.Client, "auth.challenge", map[string]any{}, &challenge)
	nonce, err := base64.StdEncoding.DecodeString(challenge.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(proof.SignedBytes(nonce, params, method))
	sig, err := ecdsa.SignASN1(rand.Reader, d.ProofKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(map[string]string{"nonce": challenge.Nonce, "sig": base64.StdEncoding.EncodeToString(sig)})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type m26s9Connection struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Engine   string  `json:"engine"`
	Kind     string  `json:"kind"`
	Username *string `json:"username"`
}

type m26s9Result struct {
	Rows         [][]any `json:"rows"`
	RowsAffected *int64  `json:"rows_affected"`
}

func m26s9Query(t *testing.T, c *client.Client, connectionID, statement string) m26s9Result {
	t.Helper()
	var res m26s9Result
	m26s9OK(t, c, "db.query", map[string]any{"connection_id": connectionID, "sql": statement}, &res)
	return res
}

func m26s9WaitRunning(t *testing.T, c *client.Client, connectionID string) {
	t.Helper()
	for deadline := time.Now().Add(m26s9ReadyWait); ; time.Sleep(time.Second) {
		var info struct {
			State string `json:"state"`
		}
		m26s9OK(t, c, "db.local.status", map[string]any{"connection_id": connectionID}, &info)
		if info.State == "running" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the database is %s, want running", info.State)
		}
	}
}

// m26s9Env waits for the file of the stub and returns its two lines. The values hold a
// password, so no failure prints them.
func m26s9Env(t *testing.T, path string) (postgres, mysql *url.URL) {
	t.Helper()
	for deadline := time.Now().Add(m26s9CallWait); ; time.Sleep(100 * time.Millisecond) {
		data, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Fields(string(data))
			if len(lines) != 2 {
				t.Fatalf("the session got %d database variables, want 2", len(lines))
			}
			parsed := make([]*url.URL, 2)
			for i, line := range lines {
				u, err := url.Parse(line)
				if err != nil || u.User == nil || u.Port() == "" {
					t.Fatalf("database variable %d of the session is not a filled URL", i)
				}
				parsed[i] = u
			}
			return parsed[0], parsed[1]
		}
		if time.Now().After(deadline) {
			t.Fatal("the session did not write its variables")
		}
	}
}

// F26.1 and F26.3 on both engines: the databases of the project file start, load their
// schema and reach a new session as variables; over a saved connection to the same server a
// write is refused until an admin unlocks it.
func TestF26_1_F26_3_localDatabasesAndLockedRemoteConnections(t *testing.T) {
	program, err := exec.LookPath("docker")
	if err != nil {
		if program, err = exec.LookPath("podman"); err != nil {
			t.Fatal("this test needs docker or podman on PATH")
		}
	}
	for _, image := range []string{m26s9PostgresImage, m26s9MySQLImage} {
		m26s9Run(t, "", m26s9PullWait, program, "pull", image)
	}

	// A new id per run, so that no volume of an earlier run has another password.
	projectID := fmt.Sprintf("01J%023d", time.Now().UnixNano())
	// Registered before the daemon starts, so it runs after the daemon has stopped. The
	// daemon never removes a volume, so the test does.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), m26s9CallWait)
		defer cancel()
		for _, dbID := range []string{"pg", "my"} {
			name := brand.Slug + "-" + projectID + "-" + dbID
			_ = exec.CommandContext(ctx, program, "rm", "-f", name).Run()
			_ = exec.CommandContext(ctx, program, "volume", "rm", "-f", name).Run()
		}
	})

	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp" // short enough for a Unix socket
	}
	home, err := os.MkdirTemp(root, "db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	cfg, err := json.Marshal(map[string]any{"features": []feature.Key{feature.Agent, feature.Sessions, feature.DB}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(l.Config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}

	stubs := harness.NewStubs(t)
	stubs.Install()
	envFile := filepath.Join(stubs.Dir, "session-env")
	m26s9Stub(t, stubs.Dir, m26s9Agent(t), envFile)

	r := harness.Start(m26s9TB{t, home}, harness.Options{Modules: []daemon.Module{
		m26s9Module(t, daemon.OrderVault), m26s9Module(t, daemon.OrderTerminal), m26s9Module(t, daemon.OrderAgent),
		m26s9Module(t, daemon.OrderHook), m26s9Module(t, daemon.OrderSession), m26s9Module(t, daemon.OrderDB),
	}})
	owner := r.PairOwner(t)
	c := owner.Client

	dir := t.TempDir()
	projectFile, err := json.Marshal(map[string]any{"databases": []map[string]any{
		{"id": "pg", "engine": "postgres", "image": m26s9PostgresImage,
			"env": map[string]string{"DATABASE_URL": "postgres://{user}:{password}@127.0.0.1:{port}/{database}"}},
		{"id": "my", "engine": "mysql", "image": m26s9MySQLImage,
			"env": map[string]string{"MYSQL_URL": "mysql://{user}:{password}@127.0.0.1:{port}/{database}"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, brand.ProjectFile), projectFile, 0o600); err != nil {
		t.Fatal(err)
	}
	identity := []string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}
	m26s9Run(t, dir, m26s9CallWait, "git", "init", "-b", "main")
	m26s9Run(t, dir, m26s9CallWait, "git", append(identity, "commit", "--allow-empty", "-m", "first")...)
	if _, err := r.DB.Exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at)
		VALUES (?, 'p', 'P', ?, 'main', 1)`, projectID, dir); err != nil {
		t.Fatal(err)
	}

	var list struct {
		Connections []m26s9Connection `json:"connections"`
	}
	m26s9OK(t, c, "db.connections.list", map[string]any{"project_id": projectID}, &list)
	local := map[string]m26s9Connection{}
	for _, conn := range list.Connections {
		if conn.Kind == "local" {
			local[conn.Engine] = conn
		}
	}
	if len(local) != 2 {
		t.Fatalf("%d local databases listed, want 2", len(local))
	}
	for _, conn := range local {
		m26s9OK(t, c, "db.local.start", map[string]any{"connection_id": conn.ID}, nil)
	}
	for _, conn := range local {
		m26s9WaitRunning(t, c, conn.ID)
	}

	var started struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
	}
	m26s9OK(t, c, "session.start", map[string]any{
		"project_id": projectID, "name": "databases", "isolated": false,
		"base_branch": nil, "permission_mode": nil, "model": nil, "prompt": nil,
	}, &started)
	postgresURL, mysqlURL := m26s9Env(t, envFile)
	defer m26s9Call(t, c, "session.end", map[string]any{"session_id": started.Session.ID}, nil)

	for engine, from := range map[string]*url.URL{"postgres": postgresURL, "mysql": mysqlURL} {
		t.Run(engine, func(t *testing.T) {
			here := local[engine].ID
			m26s9Query(t, c, here, "CREATE TABLE users (id INT PRIMARY KEY)")
			m26s9Query(t, c, here, "INSERT INTO users (id) VALUES (1), (2)")
			schema := m26s9OK(t, c, "db.schema", map[string]any{"connection_id": here}, nil)
			if !strings.Contains(string(schema), `"users"`) {
				t.Error("the schema has no table users")
			}

			port, err := strconv.Atoi(from.Port())
			if err != nil {
				t.Fatal("the port of the session's variable is not a number")
			}
			password, _ := from.User.Password()
			var created struct {
				Connection m26s9Connection `json:"connection"`
			}
			m26s9OK(t, c, "db.connections.create", map[string]any{
				"project_id": projectID, "name": "remote " + engine, "engine": engine, "kind": "remote",
				"host": "127.0.0.1", "port": port, "database": strings.TrimPrefix(from.Path, "/"),
				"username": from.User.Username(), "password": password, "ssl_mode": "disable",
			}, &created)
			there := created.Connection.ID
			m26s9OK(t, c, "db.connections.test", map[string]any{"connection_id": there}, nil)

			for _, statement := range []string{"DELETE FROM users", "SELECT 1; DELETE FROM users"} {
				_, code := m26s9Call(t, c, "db.query", map[string]any{"connection_id": there, "sql": statement}, nil)
				if code != "failed_precondition" {
					t.Errorf("locked %q: code %q, want failed_precondition", statement, code)
				}
			}
			if n := len(m26s9Query(t, c, there, "SELECT id FROM users").Rows); n != 2 {
				t.Fatalf("%d rows after the refused writes, want 2", n)
			}

			params, err := json.Marshal(map[string]any{"connection_id": there, "minutes": 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, code := m26s9Call(t, c, "db.unlock", json.RawMessage(params),
				m26s9Proof(t, owner, "db.unlock", params)); code != "" {
				t.Fatalf("db.unlock: refused with %q", code)
			}
			res := m26s9Query(t, c, there, "DELETE FROM users")
			if res.RowsAffected == nil || *res.RowsAffected != 2 {
				t.Error("the unlocked delete did not report 2 rows")
			}
			if n := len(m26s9Query(t, c, here, "SELECT id FROM users").Rows); n != 0 {
				t.Errorf("%d rows after the unlocked delete, want 0", n)
			}
		})
	}
}
