package db

// F-26, local databases. The container program is a stub in memory, set as localState.run,
// and the real connection is a stub set as localState.ping. No failure message prints a
// password, a URL or an env file.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/vault"
)

type m26s4Key []byte

func (k m26s4Key) MasterKey() ([]byte, error) { return bytes.Clone(k), nil }

type m26s4Container struct {
	labels  map[string]string
	image   string
	running bool
	port    string
	inner   string
}

// m26s4Docker is the stub of docker and podman.
type m26s4Docker struct {
	t  *testing.T
	mu sync.Mutex

	absent  bool // neither program is installed
	stopped bool // docker is installed and its daemon does not answer
	failRun bool

	containers map[string]*m26s4Container
	volumes    map[string]map[string]string
	calls      [][]string
	envFiles   []string // the content of each env file, read during run
	envPaths   []string
}

func (f *m26s4Docker) run(_ context.Context, argv []string) (cmdResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slices.Clone(argv))
	program, args := argv[0], argv[1:]
	if f.absent {
		return cmdResult{exit: -1}, exec.ErrNotFound
	}
	ok := func(out string) (cmdResult, error) { return cmdResult{stdout: out}, nil }
	missing := func(what string) (cmdResult, error) {
		return cmdResult{stderr: "Error: No such " + what, exit: 1}, nil
	}
	asJSON := func(v any) (cmdResult, error) {
		b, err := json.Marshal([]any{v})
		if err != nil {
			f.t.Error(err)
		}
		return ok(string(b))
	}
	switch {
	case args[0] == "--version":
		if program == "podman" {
			return ok("podman version 5.3.1\n")
		}
		return ok("Docker version 27.3.1, build ce12230\n")
	case args[0] == "info":
		if f.stopped && program == "docker" {
			return cmdResult{stderr: "Cannot connect to the Docker daemon", exit: 1}, nil
		}
		return ok("27.3.1\n")
	case args[0] == "container" && args[1] == "inspect":
		c := f.containers[args[2]]
		if c == nil {
			return missing("container")
		}
		return asJSON(map[string]any{
			"Config": map[string]any{"Image": c.image, "Labels": c.labels},
			"State":  map[string]any{"Running": c.running},
			"HostConfig": map[string]any{"PortBindings": map[string]any{
				c.inner + "/tcp": []any{map[string]any{"HostIp": "127.0.0.1", "HostPort": c.port}},
			}},
		})
	case args[0] == "volume" && args[1] == "inspect":
		labels, found := f.volumes[args[2]]
		if !found {
			return missing("volume")
		}
		return asJSON(map[string]any{"Labels": labels})
	case args[0] == "volume" && args[1] == "create":
		labels := map[string]string{}
		for i := 2; i+1 < len(args); i += 2 {
			k, v, _ := strings.Cut(args[i+1], "=")
			labels[k] = v
		}
		f.volumes[args[len(args)-1]] = labels
		return ok("")
	case args[0] == "run":
		if f.failRun {
			return cmdResult{stderr: "it failed", exit: 125}, nil
		}
		c := &m26s4Container{labels: map[string]string{}, image: args[len(args)-1], running: true}
		name := ""
		for i := 1; i < len(args)-1; i++ {
			switch args[i] {
			case "--detach":
				continue
			case "--name":
				name = args[i+1]
			case "--label":
				k, v, _ := strings.Cut(args[i+1], "=")
				c.labels[k] = v
			case "--publish":
				parts := strings.Split(args[i+1], ":")
				c.port, c.inner = parts[1], parts[2]
			case "--env-file":
				f.readEnvFile(args[i+1])
			case "--volume", "--memory":
			default:
				f.t.Errorf("run: unexpected argument %q", args[i])
			}
			i++
		}
		f.containers[name] = c
		return ok("abc\n")
	case args[0] == "stop":
		if c := f.containers[args[len(args)-1]]; c != nil {
			c.running = false
		}
		return ok("")
	case args[0] == "rm":
		delete(f.containers, args[len(args)-1])
		return ok("")
	}
	f.t.Errorf("unexpected call: %v", argv)
	return cmdResult{exit: 1}, nil
}

func (f *m26s4Docker) readEnvFile(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		f.t.Errorf("env file: %v", err)
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		f.t.Errorf("env file: %v", err)
	} else if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		f.t.Errorf("env file mode %v, want 0600", st.Mode().Perm())
	}
	f.envFiles = append(f.envFiles, string(b))
	f.envPaths = append(f.envPaths, path)
}

// called returns the calls whose first arguments after the program are prefix.
func (f *m26s4Docker) called(prefix ...string) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if len(c) > len(prefix) && slices.Equal(c[1:1+len(prefix)], prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *m26s4Docker) isRunning(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[name] != nil && f.containers[name].running
}

func (f *m26s4Docker) hasVolume(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, found := f.volumes[name]
	return found
}

type m26s4Rig struct {
	s       *Service
	db      *sql.DB
	clk     *clock.Fake
	docker  *m26s4Docker
	project string
	secrets *testkit.Secrets
	capture *testkit.Capture
	notUp   atomic.Bool // the database does not accept a connection yet
}

// m26s4New makes a service over a project whose file has these databases.
func m26s4New(t *testing.T, features []string, databases ...map[string]any) *m26s4Rig {
	t.Helper()
	dir, data := t.TempDir(), t.TempDir()
	file, err := json.Marshal(map[string]any{"databases": databases})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, brand.ProjectFile), file, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(data, brand.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	ids := id.NewGenerator(clk.Now)
	st, err := secret.New(m26s4Key(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	v, err := vault.New(db, st, clk, ids)
	if err != nil {
		t.Fatal(err)
	}
	r := &m26s4Rig{db: db, clk: clk, project: ids.ULID(), secrets: testkit.NewSecrets()}
	r.capture = r.secrets.NewCapture()
	r.docker = &m26s4Docker{t: t, containers: map[string]*m26s4Container{}, volumes: map[string]map[string]string{}}
	if _, err := db.Exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'p', ?, 'main', 1)`,
		r.project, dir); err != nil {
		t.Fatal(err)
	}
	r.s, err = New(Config{
		DB: db, Clock: clk, IDs: ids, Logger: r.capture.Logger(), Vault: v, DataDir: data,
		Features: feature.New(features, r.capture.Logger()),
		Project:  func(context.Context, string) (string, error) { return dir, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.s.local.run = r.docker.run
	r.s.local.ping = func(context.Context, Conn) error {
		if r.notUp.Load() {
			return errors.New("not yet")
		}
		return nil
	}
	t.Cleanup(func() { _ = r.s.Close() })
	return r
}

func (r *m26s4Rig) name(dbID string) string { return brand.Slug + "-" + r.project + "-" + dbID }

func (r *m26s4Rig) ids(t *testing.T) []string {
	t.Helper()
	ids, err := r.s.SyncLocal(t.Context(), r.project)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// settle waits until no start runs in the background.
func (r *m26s4Rig) settle(t *testing.T) {
	t.Helper()
	m26s4Eventually(t, func() bool {
		r.s.local.mu.Lock()
		defer r.s.local.mu.Unlock()
		for _, d := range r.s.local.dbs {
			if d.starting {
				return false
			}
		}
		return true
	})
}

func (r *m26s4Rig) start(t *testing.T, connID string) int {
	t.Helper()
	got, err := r.s.StartLocal(t.Context(), connID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Port == nil {
		t.Fatal("start: no port")
	}
	r.settle(t)
	return *got.Port
}

func (r *m26s4Rig) password(t *testing.T, dbID string) string {
	t.Helper()
	values, err := r.s.cfg.Vault.Values(t.Context(), vault.Scope("project"), r.project)
	if err != nil {
		t.Fatal(err)
	}
	pw := values[secretKey+dbID]
	if pw == "" {
		t.Fatal("no password in the vault")
	}
	return r.secrets.Add(t, "password of "+dbID, pw)
}

func (r *m26s4Rig) rowPort(t *testing.T, connID string) int {
	t.Helper()
	port, err := r.s.rowPort(t.Context(), connID)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func m26s4Eventually(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("the condition did not come true in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func m26s4FreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func m26s4Entry(dbID, engine, image string, port int) map[string]any {
	e := map[string]any{"id": dbID, "engine": engine, "port": port,
		"env": map[string]string{"DATABASE_URL": engine + "://{user}:{password}@127.0.0.1:{port}/{database}"}}
	if image != "" {
		e["image"] = image
	}
	return e
}

func m26s4Code(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.DataCode
	}
	return ""
}

var m26s4On = []string{"db"}

func TestF26_A1_containerArgumentsAndDatabaseURL(t *testing.T) {
	declared := m26s4FreePort(t)
	r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "postgres:17", declared))
	conn := r.ids(t)[0]
	port := r.start(t, conn)
	pw := r.password(t, "main")
	name := r.name("main")

	labels := []string{
		"--label", brand.Slug + ".product=" + brand.Slug,
		"--label", brand.Slug + ".project=" + r.project,
		"--label", brand.Slug + ".database=main",
	}
	wantVolume := slices.Concat([]string{"docker", "volume", "create"}, labels,
		[]string{"--label", brand.Slug + ".image=postgres:17", name})
	volumes := r.docker.called("volume", "create")
	if len(volumes) != 1 || !slices.Equal(volumes[0], wantVolume) {
		t.Errorf("volume create = %v, want %v", volumes, wantVolume)
	}
	runs := r.docker.called("run")
	if len(runs) != 1 || len(r.docker.envPaths) != 1 {
		t.Fatalf("%d run calls and %d env files, want 1 and 1", len(runs), len(r.docker.envPaths))
	}
	want := slices.Concat([]string{"docker", "run", "--detach", "--name", name}, labels, []string{
		"--volume", name + ":/var/lib/postgresql/data",
		"--publish", "127.0.0.1:" + strconv.Itoa(port) + ":5432",
		"--memory", "1g",
		"--env-file", r.docker.envPaths[0],
		"postgres:17",
	})
	if !slices.Equal(runs[0], want) {
		t.Errorf("run = %v, want %v", runs[0], want)
	}
	if !strings.Contains(r.docker.envFiles[0], "POSTGRES_PASSWORD="+pw+"\n") {
		t.Error("the env file does not carry the password")
	}
	if _, err := os.Stat(r.docker.envPaths[0]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the env file is still there: %v", err)
	}
	for _, call := range r.docker.calls {
		r.secrets.AssertAbsent(t, "an argument list", []byte(strings.Join(call, " ")))
	}
	r.secrets.AssertAbsent(t, "the log", []byte(r.capture.Text()))

	env, err := r.s.LocalEnv(t.Context(), r.project)
	if err != nil {
		t.Fatal(err)
	}
	if env["DATABASE_URL"] != "postgres://app:"+pw+"@127.0.0.1:"+strconv.Itoa(port)+"/app" {
		t.Error("DATABASE_URL does not have the user, password, real port and database")
	}
	if got := r.rowPort(t, conn); got != port {
		t.Errorf("row port %d, want %d", got, port)
	}
	status, err := r.s.LocalStatus(t.Context(), conn)
	if err != nil || status.State != localRunning {
		t.Errorf("status %q, %v; want running", status.State, err)
	}
}

func TestF26_A1_startingUntilAConnectionWorks(t *testing.T) {
	r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", m26s4FreePort(t)))
	r.notUp.Store(true)
	conn := r.ids(t)[0]
	got, err := r.s.StartLocal(t.Context(), conn)
	if err != nil || got.State != localStarting {
		t.Fatalf("start %q, %v; want starting", got.State, err)
	}
	got, err = r.s.LocalStatus(t.Context(), conn)
	if err != nil || got.State != localStarting {
		t.Fatalf("status %q, %v; want starting", got.State, err)
	}
	r.notUp.Store(false)
	m26s4Eventually(t, func() bool {
		r.clk.Advance(readyEvery)
		got, err := r.s.LocalStatus(t.Context(), conn)
		return err == nil && got.State == localRunning
	})
}

func TestF26_A2_idleContainerStopsAndVolumeStays(t *testing.T) {
	r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", m26s4FreePort(t)))
	conn := r.ids(t)[0]
	r.start(t, conn)
	name := r.name("main")

	r.clk.Advance(idleStop - time.Minute)
	r.s.reapIdle(t.Context())
	if !r.docker.isRunning(name) {
		t.Fatal("stopped before 30 idle minutes")
	}
	r.clk.Advance(time.Minute)
	r.s.reapIdle(t.Context())
	if r.docker.isRunning(name) {
		t.Fatal("still running after 30 idle minutes")
	}
	if !r.docker.hasVolume(name) || len(r.docker.called("volume", "rm")) != 0 {
		t.Fatal("the volume did not stay")
	}
	got, err := r.s.LocalStatus(t.Context(), conn)
	if err != nil || got.State != localStopped {
		t.Fatalf("status %q, %v; want stopped", got.State, err)
	}
	// The next start takes the same volume and password.
	pw := r.password(t, "main")
	r.start(t, conn)
	if len(r.docker.called("volume", "create")) != 1 {
		t.Error("a second volume was made")
	}
	if r.password(t, "main") != pw {
		t.Error("the password changed")
	}
}

func TestF26_A2_theBackgroundWorkStopsAnIdleContainer(t *testing.T) {
	r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", m26s4FreePort(t)))
	r.start(t, r.ids(t)[0])
	began := r.clk.Now()
	m26s4Eventually(t, func() bool {
		r.clk.Advance(idleEvery)
		return !r.docker.isRunning(r.name("main"))
	})
	if idle := r.clk.Now().Sub(began); idle < idleStop {
		t.Errorf("stopped after %s", idle)
	}
}

func TestF26_A2_aSessionKeepsItAwake(t *testing.T) {
	r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", m26s4FreePort(t)))
	done := r.s.Use(r.project)
	r.start(t, r.ids(t)[0])
	name := r.name("main")

	r.clk.Advance(2 * idleStop)
	r.s.reapIdle(t.Context())
	if !r.docker.isRunning(name) {
		t.Fatal("stopped while in use")
	}
	done()
	done() // a second call changes nothing
	r.s.reapIdle(t.Context())
	if !r.docker.isRunning(name) {
		t.Fatal("stopped at once when the use ended")
	}
	r.clk.Advance(idleStop)
	r.s.reapIdle(t.Context())
	if r.docker.isRunning(name) {
		t.Fatal("still running 30 minutes after the use ended")
	}
}

func TestF26_A2_aContainerLeftRunningIsStoppedAfterARestart(t *testing.T) {
	r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", m26s4FreePort(t)))
	r.start(t, r.ids(t)[0])
	r.s.local.close()
	r.s.local = localState{run: r.docker.run, ping: r.s.local.ping}

	if err := r.s.ResumeLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(idleStop)
	r.s.reapIdle(t.Context())
	m26s4Eventually(t, func() bool { return !r.docker.isRunning(r.name("main")) })
}

func TestF26_A5_withoutARuntime(t *testing.T) {
	for label, setup := range map[string]func(*m26s4Docker){
		"no program": func(f *m26s4Docker) { f.absent = true },
		// Podman is there and does not replace an installed Docker.
		"docker does not answer": func(f *m26s4Docker) { f.stopped = true },
	} {
		t.Run(label, func(t *testing.T) {
			r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", m26s4FreePort(t)))
			setup(r.docker)
			conn := r.ids(t)[0]
			_, err := r.s.StartLocal(t.Context(), conn)
			if m26s4Code(err) != "failed_precondition" {
				t.Fatalf("start: %v", err)
			}
			var e *rpc.Error
			if !errors.As(err, &e) || !strings.Contains(e.Message, "containers integration") {
				t.Errorf("the answer does not name the integration: %v", err)
			}
			if err := r.s.StartProject(t.Context(), r.project); m26s4Code(err) != "failed_precondition" {
				t.Errorf("start of the project: %v", err)
			}
			if _, err := r.s.LocalStatus(t.Context(), conn); m26s4Code(err) != "failed_precondition" {
				t.Errorf("status: %v", err)
			}
			if len(r.docker.called("run")) != 0 {
				t.Error("something was run")
			}
			for _, call := range r.docker.called("info") {
				if call[0] == "podman" {
					t.Error("podman replaced a stopped docker")
				}
			}

			// A remote connection does not need the runtime.
			remote := r.s.cfg.IDs.ULID()
			if _, err := r.db.Exec(`INSERT INTO db_connections (id, project_id, name, engine, kind, created_at)
				VALUES (?, ?, 'staging', 'postgres', 'remote', 1)`, remote, r.project); err != nil {
				t.Fatal(err)
			}
			before := len(r.docker.calls)
			target, err := r.s.target(t.Context(), remote)
			if err != nil || target.ProjectID != r.project {
				t.Errorf("remote connection: %v", err)
			}
			if _, err := r.s.StartLocal(t.Context(), remote); m26s4Code(err) != "invalid_argument" {
				t.Errorf("a remote connection was started as a local one: %v", err)
			}
			if len(r.docker.calls) != before {
				t.Error("the runtime was asked about a remote connection")
			}
		})
	}
}

func TestF26_edge_takenPortMovesToTheNextOne(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	taken := ln.Addr().(*net.TCPAddr).Port
	r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", taken))
	conn := r.ids(t)[0]
	port := r.start(t, conn)
	if port <= taken {
		t.Fatalf("port %d, want one after %d", port, taken)
	}
	if got := r.rowPort(t, conn); got != port {
		t.Errorf("row port %d, want %d", got, port)
	}
	env, err := r.s.LocalEnv(t.Context(), r.project)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(env["DATABASE_URL"], "@127.0.0.1:"+strconv.Itoa(port)+"/app") {
		t.Error("DATABASE_URL does not follow the port")
	}
}

func TestF26_images_defaultsAndEntries(t *testing.T) {
	r := m26s4New(t, m26s4On,
		m26s4Entry("pg", "postgres", "", m26s4FreePort(t)),
		m26s4Entry("my", "mysql", "", m26s4FreePort(t)),
		m26s4Entry("old", "postgres", "postgres:17", m26s4FreePort(t)),
		m26s4Entry("new", "postgres", "postgres:19.0", m26s4FreePort(t)))
	for _, conn := range r.ids(t) {
		r.start(t, conn)
	}
	for dbID, want := range map[string]struct{ image, path string }{
		"pg":  {"postgres:19.0", "/var/lib/postgresql"},
		"my":  {"mysql:9.7.4.1", "/var/lib/mysql"},
		"old": {"postgres:17", "/var/lib/postgresql/data"},
		"new": {"postgres:19.0", "/var/lib/postgresql"},
	} {
		name := r.name(dbID)
		found := false
		for _, run := range r.docker.called("run") {
			if !slices.Contains(run, name) {
				continue
			}
			found = true
			if run[len(run)-1] != want.image {
				t.Errorf("%s: image %q, want %q", dbID, run[len(run)-1], want.image)
			}
			if !slices.Contains(run, name+":"+want.path) {
				t.Errorf("%s: the volume is not mounted at %s", dbID, want.path)
			}
		}
		if !found {
			t.Errorf("%s: not run", dbID)
		}
	}
}

func TestF26_images_mountPath(t *testing.T) {
	const old, current = "/var/lib/postgresql/data", "/var/lib/postgresql"
	for image, want := range map[string]string{
		"postgres:17":                   old,
		"postgres:17.5-alpine":          old,
		"postgres:16@sha256:abc":        old,
		"postgres:18":                   current,
		"postgres:19.0":                 current,
		"postgres":                      current,
		"postgres:alpine":               current,
		"registry:5000/postgres":        current,
		"registry:5000/team/postgres:9": old,
	} {
		if got := mountPath(enginePostgres, image); got != want {
			t.Errorf("%s: %s, want %s", image, got, want)
		}
	}
}

func TestF26_images_anExistingVolumeKeepsItsImage(t *testing.T) {
	r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", m26s4FreePort(t)))
	name := r.name("main")
	r.docker.volumes[name] = map[string]string{
		brand.Slug + ".product": brand.Slug, brand.Slug + ".project": r.project,
		brand.Slug + ".database": "main", brand.Slug + ".image": "postgres:17",
	}
	r.start(t, r.ids(t)[0])
	runs := r.docker.called("run")
	if len(runs) != 1 || runs[0][len(runs[0])-1] != "postgres:17" ||
		!slices.Contains(runs[0], name+":/var/lib/postgresql/data") {
		t.Errorf("run = %v", runs)
	}
	if len(r.docker.called("volume", "create")) != 0 {
		t.Error("the volume was made again")
	}
}

func TestF26_images_defaultsAreRecorded(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "VERSIONS.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{defaultPostgresImage, defaultMySQLImage} {
		if !strings.Contains(string(b), "- "+image) {
			t.Errorf("docs/VERSIONS.md does not list %s", image)
		}
	}
}

func TestF26_edge_foreignObjectsAreNotTouched(t *testing.T) {
	for _, kind := range []string{"container", "volume"} {
		t.Run(kind, func(t *testing.T) {
			r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", m26s4FreePort(t)))
			name := r.name("main")
			if kind == "container" {
				r.docker.containers[name] = &m26s4Container{running: true, port: "5432", inner: "5432"}
			} else {
				r.docker.volumes[name] = map[string]string{}
			}
			conn := r.ids(t)[0]
			if _, err := r.s.StartLocal(t.Context(), conn); m26s4Code(err) != "failed_precondition" {
				t.Errorf("start: %v", err)
			}
			if kind == "container" {
				if _, err := r.s.StopLocal(t.Context(), conn); m26s4Code(err) != "failed_precondition" {
					t.Errorf("stop: %v", err)
				}
			}
			for _, verb := range []string{"run", "stop", "rm"} {
				if len(r.docker.called(verb)) != 0 {
					t.Errorf("%s was called", verb)
				}
			}
		})
	}
}

func TestF26_edge_aFailedRunIsStoppedAndSaysNoPassword(t *testing.T) {
	r := m26s4New(t, m26s4On, m26s4Entry("main", "postgres", "", m26s4FreePort(t)))
	r.docker.failRun = true
	conn := r.ids(t)[0]
	r.start(t, conn)
	got, err := r.s.LocalStatus(t.Context(), conn)
	if err != nil || got.State != localStopped {
		t.Errorf("status %q, %v; want stopped", got.State, err)
	}
	r.password(t, "main")
	r.secrets.AssertAbsent(t, "the log", []byte(r.capture.Text()))
}

func TestF26_local_switchOff(t *testing.T) {
	r := m26s4New(t, nil, m26s4Entry("main", "postgres", "", 5432))
	if _, err := r.s.StartLocal(t.Context(), "x"); m26s4Code(err) != "unavailable" {
		t.Errorf("start: %v", err)
	}
	if _, err := r.s.StopLocal(t.Context(), "x"); m26s4Code(err) != "unavailable" {
		t.Errorf("stop: %v", err)
	}
	if _, err := r.s.LocalStatus(t.Context(), "x"); m26s4Code(err) != "unavailable" {
		t.Errorf("status: %v", err)
	}
	if err := r.s.StartProject(t.Context(), r.project); err != nil {
		t.Errorf("start of the project: %v", err)
	}
	if err := r.s.ResumeLocal(t.Context()); err != nil {
		t.Errorf("resume: %v", err)
	}
	r.s.Use(r.project)()
	env, err := r.s.LocalEnv(t.Context(), r.project)
	if err != nil || len(env) != 0 {
		t.Errorf("environment: %d variables, %v", len(env), err)
	}
	var rows int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM db_connections`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 || len(r.docker.calls) != 0 {
		t.Errorf("%d rows and %d calls with the switch off", rows, len(r.docker.calls))
	}
}
