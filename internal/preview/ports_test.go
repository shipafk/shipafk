package preview

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/service"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/conpty"
	"github.com/shipafk/shipafk/internal/terminal/ptyunix"
)

const (
	testMember  = "01J0000000000000000000000A"
	testProject = "01J0000000000000000000000B"
	otherOne    = "01J0000000000000000000000C"
	testSession = "550e8400-e29b-41d4-a716-446655440000"

	// firstChild is above the highest process id of any system, so that a made-up process
	// is never the test itself.
	firstChild = 5_000_000
	outsider   = 6_000_000

	// The test binary is a helper process when helperVar is set.
	helperVar   = "PREVIEW_TEST_HELPER"
	portFileVar = "PREVIEW_TEST_PORT_FILE"
	helperLife  = 2 * time.Minute

	projectFile = `{
  "schema": 1,
  "actions": [
    {"id": "dev", "label": "Dev server", "kind": "service", "command": "serve", "port": 3000},
    {"id": "web", "label": "Web", "kind": "task", "command": "make web", "port": 5173},
    {"id": "low", "label": "Low", "kind": "task", "command": "make low", "port": 80}
  ]
}
`
)

// TestMain runs the helpers: "shell" runs "middle" and stays, "middle" starts "server" and
// ends, so the server is left behind, and "server" listens on the loopback.
func TestMain(m *testing.M) {
	role := os.Getenv(helperVar)
	if role == "" {
		os.Exit(m.Run())
	}
	self, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	child := func(next string) *exec.Cmd {
		c := exec.Command(self)
		c.Env = append(os.Environ(), helperVar+"="+next)
		return c
	}
	switch role {
	case "shell":
		if child("middle").Run() != nil {
			os.Exit(3)
		}
	case "middle":
		if child("server").Start() != nil {
			os.Exit(4)
		}
		os.Exit(0)
	case "server":
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			os.Exit(5)
		}
		defer l.Close()
		file := os.Getenv(portFileVar)
		port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
		if os.WriteFile(file+".tmp", []byte(port), 0o600) != nil || os.Rename(file+".tmp", file) != nil {
			os.Exit(6)
		}
	}
	time.Sleep(helperLife)
	os.Exit(0)
}

// fakeSystem is a host made of the sockets and the process tree a test names.
type fakeSystem struct {
	list     []socket
	children map[int][]int
	err      error
}

func (f *fakeSystem) sockets(context.Context) ([]socket, error) { return slices.Clone(f.list), f.err }

func (f *fakeSystem) linked(_ context.Context, roots []int) (map[int]bool, error) {
	return walk(roots, f.children), nil
}

func (f *fakeSystem) listen(pid int, addr string, port int) {
	f.list = append(f.list, socket{addr: netip.MustParseAddr(addr), port: port, pid: pid})
}

type rig struct {
	t              *testing.T
	db             *sql.DB
	clk            *clock.Fake
	ids            *id.Generator
	spawner        *terminal.FakeSpawner
	terms          *terminal.Manager
	sys            *fakeSystem
	svc            *Service
	main, worktree string
	next           int
}

// newRig builds the service over two projects. With a nil spawner the terminals are fake;
// the system is fake until a test sets svc.ports.system to nil.
func newRig(t *testing.T, spawner terminal.Spawner, switches ...string) *rig {
	t.Helper()
	r := &rig{
		t: t, clk: clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), main: t.TempDir(),
		worktree: t.TempDir(), sys: &fakeSystem{children: map[int][]int{}}, next: firstChild,
	}
	r.ids = id.NewGenerator(r.clk.Now)
	db, err := store.Open(filepath.Join(t.TempDir(), brand.DatabaseFile))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	r.db = db

	otherDir := t.TempDir()
	for _, dir := range []string{r.main, otherDir} {
		if err := os.WriteFile(filepath.Join(dir, brand.ProjectFile), []byte(projectFile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'One', 'member', 1)`, testMember)
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'one', 'one', ?, 'main', 1)`,
		testProject, r.main)
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'two', 'two', ?, 'main', 1)`,
		otherOne, otherDir)
	r.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, ?, 'agent', 'one', 'awaiting_input', ?, 1, 1, 1)`, testSession, testProject, testMember, r.worktree)

	cfg := terminal.Config{DB: db, IDs: r.ids, Spawner: spawner}
	if spawner == nil {
		// A fake clock would never end the grace period of a real process.
		r.spawner = terminal.NewFakeSpawner()
		cfg.Spawner, cfg.Clock, cfg.GOOS = r.spawner, r.clk, "linux"
		cfg.Lookups = terminal.Lookups{
			Getenv: func(k string) string {
				if k == "SHELL" {
					return "/bin/bash"
				}
				return ""
			},
			LookPath:   func(f string) (string, error) { return "/usr/bin/" + f, nil },
			FileExists: func(string) bool { return false },
		}
	}
	if r.terms, err = terminal.New(cfg); err != nil {
		t.Fatalf("terminal.New: %v", err)
	}
	t.Cleanup(func() { _ = r.terms.Shutdown(context.Background()) })

	project := func(ctx context.Context, projectID string) (string, error) {
		var path string
		err := db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&path)
		return path, err
	}
	if switches == nil {
		switches = []string{string(feature.Preview)}
	}
	features := feature.New(switches, nil)
	log := audit.New(db, r.clk)
	actions, err := action.New(action.Config{
		DB: db, Clock: r.clk, IDs: r.ids, Features: features, Terminals: r.terms, Env: &env.Service{},
		Git: &gitops.Service{}, Audit: log, Project: project,
	})
	if err != nil {
		t.Fatalf("action.New: %v", err)
	}
	services, err := service.New(service.Config{
		DB: db, Clock: r.clk, IDs: r.ids, Features: features, Terminals: r.terms, Env: &env.Service{},
		Git: &gitops.Service{}, Audit: log, Actions: actions,
	})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	r.svc, err = New(Config{
		DB: db, Clock: r.clk, IDs: r.ids, Features: features, Project: project,
		Terminals: r.terms, Actions: actions, Services: services,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = r.svc.Close() })
	r.svc.ports.system = r.sys
	return r
}

func (r *rig) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(q, args...); err != nil {
		r.t.Fatalf("exec: %v", err)
	}
}

func (r *rig) open(projectID string, req terminal.OpenRequest) terminal.Info {
	r.t.Helper()
	req.ProjectID, req.Title, req.Cols, req.Rows = projectID, "term", 80, 24
	info, err := r.terms.Open(context.Background(), terminal.Caller{
		MemberID: testMember, Role: rpc.RoleMember, HasProjectAccess: func(string) bool { return true },
	}, req)
	if err != nil {
		r.t.Fatalf("Open: %v", err)
	}
	return info
}

// process opens a fake terminal of a project and returns a process started in it.
func (r *rig) process(projectID string, kind terminal.Kind) int {
	r.t.Helper()
	req := terminal.OpenRequest{Kind: kind, Cwd: r.main}
	if kind != terminal.KindShell {
		req.Argv = []string{"run"}
	}
	r.open(projectID, req)
	root := r.spawner.Proc(r.spawner.Count() - 1).Pid()
	r.next++
	r.sys.children[root] = append(r.sys.children[root], r.next)
	return r.next
}

func (r *rig) service(actionID, workdir string, port int) {
	r.t.Helper()
	r.exec(`INSERT INTO services(id, project_id, action_id, workdir, state, port) VALUES (?, ?, ?, ?, 'running', ?)`,
		r.ids.ULID(), testProject, actionID, workdir, port)
}

// ports lists the ports of the test project past the cache.
func (r *rig) ports() []Port {
	r.t.Helper()
	r.clk.Advance(cacheFor)
	got, err := r.svc.Ports(context.Background(), testProject)
	if err != nil {
		r.t.Fatalf("Ports: %v", err)
	}
	return got
}

func (r *rig) want(want ...Port) {
	r.t.Helper()
	if got := r.ports(); !slices.Equal(got, want) {
		r.t.Fatalf("Ports = %+v, want %+v", got, want)
	}
}

func TestF25_PortsAreFoundWithTheirSource(t *testing.T) {
	r := newRig(t, nil)
	r.sys.listen(r.process(testProject, terminal.KindService), "0.0.0.0", 3000)
	r.sys.listen(r.process(testProject, terminal.KindAction), "::1", 5173)
	shell := r.process(testProject, terminal.KindShell)
	r.sys.listen(shell, "127.0.0.1", 4000)
	// Both families of one server are one row.
	r.sys.listen(shell, "::", 4000)
	r.sys.listen(r.process(testProject, terminal.KindAgent), "::ffff:127.0.0.1", 4100)
	r.service("dev", r.main, 3000)

	r.want(
		Port{Port: 3000, Source: "service:dev", Root: "main"},
		Port{Port: 4000, Source: "detected"},
		Port{Port: 4100, Source: "detected"},
		Port{Port: 5173, Source: "action:web"},
	)
}

func TestF25_ServiceRowTakesThePortOfTheService(t *testing.T) {
	r := newRig(t, nil)
	r.sys.listen(r.process(testProject, terminal.KindService), "127.0.0.1", 3001)
	r.sys.listen(outsider, "127.0.0.1", 3000) // the declared port was taken
	r.service("dev", r.worktree, 3001)

	r.want(Port{Port: 3001, Source: "service:dev", Root: testSession})
}

func TestF25_PortsOfOthersAreNotListed(t *testing.T) {
	r := newRig(t, nil)
	mine := r.process(testProject, terminal.KindShell)
	r.sys.listen(r.process(otherOne, terminal.KindShell), "127.0.0.1", 3100)
	r.sys.listen(outsider, "127.0.0.1", 3200)
	r.sys.listen(0, "0.0.0.0", 3300) // the owner cannot be read
	// A declared port held by an unrelated process.
	r.sys.listen(outsider, "127.0.0.1", 5173)
	// A service whose port another project holds.
	r.service("dev", r.main, 3100)
	// Held by the project and by an outsider.
	r.sys.listen(mine, "0.0.0.0", 3400)
	r.sys.listen(outsider, "127.0.0.1", 3400)
	r.sys.listen(mine, "127.0.0.1", 3500)
	r.sys.listen(r.process(otherOne, terminal.KindShell), "::1", 3500)

	r.want()
}

func TestF25_OnlyLocalAddressesCount(t *testing.T) {
	r := newRig(t, nil)
	mine := r.process(testProject, terminal.KindShell)
	r.sys.listen(mine, "192.168.1.5", 4000)
	r.sys.listen(mine, "127.0.0.2", 4001)
	r.sys.listen(mine, "fe80::1", 4002)
	r.sys.listen(mine, "127.0.0.1", 4003)
	// The tunnel never dials this address, so the outsider takes nothing away.
	r.sys.listen(outsider, "192.168.1.5", 4003)

	r.want(Port{Port: 4003, Source: "detected"})
}

func TestF25_PortsThatAreLeftOut(t *testing.T) {
	r := newRig(t, nil)
	mine := r.process(testProject, terminal.KindShell)
	r.sys.listen(mine, "127.0.0.1", 80) // declared, and under 1024
	r.sys.listen(mine, "127.0.0.1", 1023)
	r.sys.listen(mine, "127.0.0.1", 1024)
	// The daemon's own port, whatever else holds it and whatever its address.
	r.sys.listen(mine, "127.0.0.1", 7000)
	r.sys.listen(os.Getpid(), "192.168.1.5", 7000)
	// A database container of another project.
	r.sys.listen(mine, "127.0.0.1", 5432)
	r.exec(`INSERT INTO db_connections(id, project_id, name, engine, kind, port, created_at)
		VALUES (?, ?, 'db', 'postgres', 'local', 5432, 1)`, r.ids.ULID(), otherOne)

	r.want(Port{Port: 1024, Source: "detected"})
}

func TestF25_PortsAreCachedForThreeSeconds(t *testing.T) {
	r := newRig(t, nil)
	mine := r.process(testProject, terminal.KindShell)
	r.sys.listen(mine, "127.0.0.1", 4000)
	first := Port{Port: 4000, Source: "detected"}
	r.want(first)

	r.sys.listen(mine, "127.0.0.1", 4001)
	r.clk.Advance(cacheFor - time.Millisecond)
	got, err := r.svc.Ports(context.Background(), testProject)
	if err != nil || !slices.Equal(got, []Port{first}) {
		t.Fatalf("within 3 seconds: %+v, %v; want the first list", got, err)
	}
	other, err := r.svc.Ports(context.Background(), otherOne)
	if err != nil || len(other) != 0 {
		t.Fatalf("another project: %+v, %v; want no ports", other, err)
	}
	r.clk.Advance(time.Millisecond)
	got, err = r.svc.Ports(context.Background(), testProject)
	if err != nil || len(got) != 2 {
		t.Fatalf("after 3 seconds: %+v, %v; want both ports", got, err)
	}
}

func TestF25_PortsFailures(t *testing.T) {
	t.Run("the switch is off", func(t *testing.T) {
		r := newRig(t, nil, string(feature.Actions))
		if got, err := r.svc.Ports(context.Background(), testProject); !errors.Is(err, errUnavailable) || got != nil {
			t.Fatalf("Ports = %+v, %v; want unavailable", got, err)
		}
	})
	t.Run("the system cannot be read", func(t *testing.T) {
		r := newRig(t, nil)
		r.sys.listen(r.process(testProject, terminal.KindShell), "127.0.0.1", 4000)
		r.sys.err = errors.New("no table")
		if got, err := r.svc.Ports(context.Background(), testProject); err == nil || got != nil {
			t.Fatalf("Ports = %+v, %v; want an error and no list", got, err)
		}
		// A failure is not cached.
		r.sys.err = nil
		if got, err := r.svc.Ports(context.Background(), testProject); err != nil || len(got) != 1 {
			t.Fatalf("Ports = %+v, %v; want the port", got, err)
		}
	})
}

// TestF25_ServerLeftBehindByAShellIsFound runs real processes and reads the real system: the
// parent of the server has ended and the shell is still open.
func TestF25_ServerLeftBehindByAShellIsFound(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var spawner terminal.Spawner = ptyunix.New()
	if runtime.GOOS == "windows" {
		spawner = conpty.New()
	}
	// Made before the rig, so that they are removed after the processes have ended.
	cwd, files := t.TempDir(), t.TempDir()
	r := newRig(t, spawner)
	r.svc.ports.system = nil

	portOf := func(file string) int {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			if data, err := os.ReadFile(file); err == nil {
				port, err := strconv.Atoi(string(data))
				if err != nil {
					t.Fatalf("not a port: %v", err)
				}
				return port
			}
			if time.Now().After(deadline) {
				t.Fatal("the server helper never listened")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// A server that no terminal started.
	strangerFile := filepath.Join(files, "stranger")
	stranger := exec.Command(self)
	stranger.Env = append(os.Environ(), helperVar+"=server", portFileVar+"="+strangerFile)
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stranger.Process.Kill(); _ = stranger.Wait() })
	strangerPort := portOf(strangerFile)

	mineFile := filepath.Join(files, "mine")
	r.open(testProject, terminal.OpenRequest{
		Kind: terminal.KindAction, Argv: []string{self}, Cwd: cwd,
		Env: []string{helperVar + "=shell", portFileVar + "=" + mineFile},
	})
	port := portOf(mineFile)

	r.want(Port{Port: port, Source: "detected"})
	other, err := r.svc.Ports(context.Background(), otherOne)
	if err != nil || len(other) != 0 {
		t.Fatalf("another project: %+v, %v (stranger on %d); want no ports", other, err, strangerPort)
	}
}
