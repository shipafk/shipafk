package db

// F-26, export and import. The container program is the stub of local_test.go; the client
// programs that stream are a second stub, set as dumpState.start. No failure message prints
// a password or the content of an env file.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
)

type m26s8Caller struct{ rpc.Caller }

func (m26s8Caller) MemberID() string { return "member-1" }

type m26s8End struct {
	State string  `json:"state"`
	Error *string `json:"error"`
}

type m26s8Notifier struct{ ended chan m26s8End }

func (n m26s8Notifier) Notify(_ context.Context, _ string, params any, _ rpc.Audience) {
	var e m26s8End
	b, err := json.Marshal(params)
	if err == nil && json.Unmarshal(b, &e) == nil && e.State != "running" {
		n.ended <- e
	}
}

// m26s8Tool is the stub of the programs that stream. Set its fields before a job starts and
// read what it recorded after the job has ended.
type m26s8Tool struct {
	t *testing.T

	stdout, stderr string
	exit           int
	hang           bool // run until killed, and take no input

	mu       sync.Mutex
	argvs    [][]string
	envFiles []string
	envPaths []string
	input    bytes.Buffer
	closed   bool     // the input was closed by the daemon
	events   []string // "stop", "close", "kill" in order
	killed   chan struct{}
	started  chan struct{}
}

func (f *m26s8Tool) event(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, name)
}

type m26s8Stdin struct{ f *m26s8Tool }

func (w m26s8Stdin) Write(p []byte) (int, error) {
	if w.f.hang {
		<-w.f.killed
		return 0, io.ErrClosedPipe
	}
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	return w.f.input.Write(p)
}

func (w m26s8Stdin) Close() error {
	w.f.mu.Lock()
	w.f.closed = true
	w.f.events = append(w.f.events, "close")
	w.f.mu.Unlock()
	return nil
}

func (f *m26s8Tool) start(argv []string, input bool, stdout, stderr io.Writer) (dumpProcess, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.argvs = append(f.argvs, slices.Clone(argv))
	if i := slices.Index(argv, "--env-file"); i >= 0 {
		b, err := os.ReadFile(argv[i+1])
		if err != nil {
			f.t.Errorf("env file: %v", err)
		}
		st, err := os.Stat(argv[i+1])
		if err != nil {
			f.t.Errorf("env file: %v", err)
		} else if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
			f.t.Errorf("env file mode %v, want 0600", st.Mode().Perm())
		}
		f.envFiles = append(f.envFiles, string(b))
		f.envPaths = append(f.envPaths, argv[i+1])
	}
	inputDone := make(chan struct{})
	var once sync.Once
	p := dumpProcess{}
	if input {
		p.stdin = m26s8Closer{m26s8Stdin{f}, func() { once.Do(func() { close(inputDone) }) }}
	} else {
		close(inputDone)
	}
	p.wait = func() int {
		_, _ = io.WriteString(stdout, f.stdout)
		_, _ = io.WriteString(stderr, f.stderr)
		close(f.started)
		if f.hang {
			<-f.killed
			return 137
		}
		<-inputDone
		return f.exit
	}
	p.kill = func() {
		f.event("kill")
		close(f.killed)
		once.Do(func() { close(inputDone) })
	}
	return p, nil
}

type m26s8Closer struct {
	m26s8Stdin
	done func()
}

func (c m26s8Closer) Close() error {
	err := c.m26s8Stdin.Close()
	c.done()
	return err
}

type m26s8Rig struct {
	*m26s4Rig
	tool  *m26s8Tool
	jobs  *job.Registry
	ended chan m26s8End
	dir   string // the main checkout
	conn  string

	execMu sync.Mutex
	execs  [][]string
}

// m26s8New makes a service with one running local database of this engine.
func m26s8New(t *testing.T, engine string) *m26s8Rig {
	t.Helper()
	r := &m26s8Rig{m26s4Rig: m26s4New(t, m26s4On, m26s4Entry("main", engine, "", 15432)), ended: make(chan m26s8End, 8)}
	r.tool = &m26s8Tool{t: t, killed: make(chan struct{}), started: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	r.jobs = job.New(ctx, job.Config{Notifier: m26s8Notifier{r.ended}, IDs: r.s.cfg.IDs})
	// Runs before the service and the store close.
	t.Cleanup(func() { cancel(); r.jobs.Wait() })
	r.s.cfg.Jobs = r.jobs
	r.s.dumps.start = r.tool.start
	r.s.dumps.free = func(string) (uint64, error) { return 100 << 30, nil }
	r.s.local.run = func(ctx context.Context, argv []string) (cmdResult, error) {
		if argv[1] != "exec" {
			return r.docker.run(ctx, argv)
		}
		r.execMu.Lock()
		r.execs = append(r.execs, slices.Clone(argv))
		r.execMu.Unlock()
		if slices.Contains(argv, dumpStopScript) {
			r.tool.event("stop")
		}
		return cmdResult{}, nil
	}
	dir, err := r.s.cfg.Project(t.Context(), r.project)
	if err != nil {
		t.Fatal(err)
	}
	r.dir = dir
	r.conn = r.ids(t)[0]
	r.docker.containers[r.name("main")] = &m26s4Container{running: true, port: "15432", inner: "5432", labels: map[string]string{
		brand.Slug + ".product": brand.Slug, brand.Slug + ".project": r.project, brand.Slug + ".database": "main",
	}}
	return r
}

func (r *m26s8Rig) call(t *testing.T, isImport bool, connID, name string) (string, error) {
	t.Helper()
	params, err := json.Marshal(map[string]string{"connection_id": connID, "path": name})
	if err != nil {
		t.Fatal(err)
	}
	req := &rpc.Request{Params: params, Principal: m26s8Caller{}}
	handler := r.s.exportDatabase
	if isImport {
		handler = r.s.importDatabase
	}
	got, err := handler(t.Context(), req)
	if err != nil {
		return "", err
	}
	return got.(jobAnswer).JobID, nil
}

func (r *m26s8Rig) finish(t *testing.T) m26s8End {
	t.Helper()
	var e m26s8End
	m26s4Eventually(t, func() bool {
		select {
		case e = <-r.ended:
			return true
		default:
			return false
		}
	})
	return e
}

func (r *m26s8Rig) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// files are the names in the main checkout besides the project file.
func (r *m26s8Rig) files(t *testing.T, sub string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(r.dir, sub))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() != brand.ProjectFile {
			names = append(names, e.Name())
		}
	}
	return names
}

// checkArguments compares the exec call with what surrounds the client program.
func (r *m26s8Rig) checkArguments(t *testing.T, input bool, envName string, command []string) {
	t.Helper()
	pw := r.password(t, "main")
	if len(r.tool.argvs) != 1 || len(r.tool.envPaths) != 1 {
		t.Fatalf("%d programs and %d env files, want 1 and 1", len(r.tool.argvs), len(r.tool.envPaths))
	}
	got := r.tool.argvs[0]
	want := []string{"docker", "exec"}
	if input {
		want = append(want, "-i")
	}
	want = append(want, "--env-file", r.tool.envPaths[0], r.name("main"), "sh", "-c", dumpRunScript)
	if len(got) <= len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("arguments %q, want them to start with %q", got, want)
	}
	if pid := got[len(want)]; !strings.HasPrefix(pid, "/tmp/"+brand.Slug+"-dump-") {
		t.Errorf("pid file %q", pid)
	}
	if !slices.Equal(got[len(want)+1:], command) {
		t.Errorf("command %q, want %q", got[len(want)+1:], command)
	}
	if r.tool.envFiles[0] != envName+"="+pw+"\n" {
		t.Error("the env file does not carry the password")
	}
	if _, err := os.Stat(r.tool.envPaths[0]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the env file is still there: %v", err)
	}
	for _, call := range slices.Concat(r.tool.argvs, r.docker.calls, r.execs) {
		r.secrets.AssertAbsent(t, "an argument list", []byte(strings.Join(call, " ")))
	}
	r.secrets.AssertAbsent(t, "the log", []byte(r.capture.Text()))
}

func TestF26_export_argumentsAndFile(t *testing.T) {
	for engine, want := range map[string]struct {
		env     string
		command []string
	}{
		"postgres": {"PGPASSWORD", []string{"pg_dump", "--no-owner", "--no-privileges", "-w",
			"-h", "127.0.0.1", "-U", "app", "-d", "app"}},
		"mysql": {"MYSQL_PWD", []string{"mysqldump", "--single-transaction", "--no-tablespaces",
			"--protocol=TCP", "-h", "127.0.0.1", "-u", "app", "app"}},
	} {
		t.Run(engine, func(t *testing.T) {
			r := m26s8New(t, engine)
			r.tool.stdout = "-- dump\n"
			if _, err := r.call(t, false, r.conn, "dumps/app.sql"); err != nil {
				t.Fatal(err)
			}
			if e := r.finish(t); e.State != "succeeded" {
				t.Fatalf("job %s", e.State)
			}
			got, err := os.ReadFile(filepath.Join(r.dir, "dumps", "app.sql"))
			if err != nil || string(got) != "-- dump\n" {
				t.Errorf("the file has %d bytes, %v", len(got), err)
			}
			if names := r.files(t, "dumps"); !slices.Equal(names, []string{"app.sql"}) {
				t.Errorf("files %v", names)
			}
			r.checkArguments(t, false, want.env, want.command)
		})
	}
}

func TestF26_import_argumentsAndInput(t *testing.T) {
	for engine, want := range map[string]struct {
		env     string
		command []string
	}{
		"postgres": {"PGPASSWORD", []string{"psql", "-v", "ON_ERROR_STOP=1", "--single-transaction",
			"-v", "VERBOSITY=terse", "--no-psqlrc", "--quiet", "-w", "-h", "127.0.0.1", "-U", "app", "-d", "app"}},
		"mysql": {"MYSQL_PWD", []string{"mysql", "--binary-mode", "--protocol=TCP",
			"-h", "127.0.0.1", "-u", "app", "app"}},
	} {
		t.Run(engine, func(t *testing.T) {
			r := m26s8New(t, engine)
			r.write(t, "in.sql", "SELECT 1;\n")
			if _, err := r.call(t, true, r.conn, "in.sql"); err != nil {
				t.Fatal(err)
			}
			if e := r.finish(t); e.State != "succeeded" {
				t.Fatalf("job %s", e.State)
			}
			if r.tool.input.String() != "SELECT 1;\n" || !r.tool.closed {
				t.Error("the program did not get the whole file and then its end")
			}
			r.checkArguments(t, true, want.env, want.command)
		})
	}
}

func TestF26_import_remoteIsRefused(t *testing.T) {
	r := m26s8New(t, "postgres")
	r.write(t, "in.sql", "SELECT 1;\n")
	remote := r.s.cfg.IDs.ULID()
	if _, err := r.db.Exec(`INSERT INTO db_connections (id, project_id, name, engine, kind, created_at)
		VALUES (?, ?, 'staging', 'postgres', 'remote', 1)`, remote, r.project); err != nil {
		t.Fatal(err)
	}
	for _, isImport := range []bool{true, false} {
		name := "out.sql"
		if isImport {
			name = "in.sql"
		}
		if _, err := r.call(t, isImport, remote, name); m26s4Code(err) != "failed_precondition" {
			t.Errorf("import %v: %v", isImport, err)
		}
	}
	if len(r.tool.argvs) != 0 || len(r.docker.calls) != 0 {
		t.Error("the runtime was used for a remote connection")
	}
}

func TestF26_import_failureReportsTheLastLines(t *testing.T) {
	for engine, sentence := range map[string]string{
		"postgres": "rolled back",
		"mysql":    mysqlNoUndo,
	} {
		t.Run(engine, func(t *testing.T) {
			r := m26s8New(t, engine)
			pw := r.password(t, "main")
			r.write(t, "in.sql", "SELECT;\n")
			r.tool.exit = 3
			r.tool.stderr = "first\nsecond\nthird\nfourth\nfifth\nERROR: syntax error with " + pw + "\nlast\n"
			if _, err := r.call(t, true, r.conn, "in.sql"); err != nil {
				t.Fatal(err)
			}
			e := r.finish(t)
			if e.State != "failed" || e.Error == nil {
				t.Fatalf("job %s", e.State)
			}
			r.secrets.AssertAbsent(t, "the job's error", []byte(*e.Error))
			for _, want := range []string{sentence, "ERROR: syntax error", "\nlast", "third"} {
				if !strings.Contains(*e.Error, want) {
					t.Errorf("the error lacks %q", want)
				}
			}
			if strings.Contains(*e.Error, "second") {
				t.Error("more than the last lines")
			}
			if engine == "postgres" && strings.Contains(*e.Error, mysqlNoUndo) {
				t.Error("a PostgreSQL import is said not to be undone")
			}
			r.secrets.AssertAbsent(t, "the log", []byte(r.capture.Text()))
		})
	}
}

func TestF26_export_failureLeavesNoFile(t *testing.T) {
	r := m26s8New(t, "postgres")
	r.tool.stdout, r.tool.stderr, r.tool.exit = "half", "pg_dump: error: it broke\n", 1
	if _, err := r.call(t, false, r.conn, "out.sql"); err != nil {
		t.Fatal(err)
	}
	e := r.finish(t)
	if e.State != "failed" || e.Error == nil || !strings.Contains(*e.Error, "it broke") {
		t.Fatalf("job %s", e.State)
	}
	if names := r.files(t, "."); len(names) != 0 {
		t.Errorf("files left: %v", names)
	}
}

func TestF26_export_stopsWhenTheDiskRunsShort(t *testing.T) {
	r := m26s8New(t, "postgres")
	r.s.dumps.free = func(string) (uint64, error) { return uint64(dumpDiskReserve) + 3, nil }
	r.tool.stdout, r.tool.hang = "more than three bytes", true
	if _, err := r.call(t, false, r.conn, "out.sql"); err != nil {
		t.Fatal(err)
	}
	if e := r.finish(t); e.State != "failed" {
		t.Fatalf("job %s", e.State)
	}
	if names := r.files(t, "."); len(names) != 0 {
		t.Errorf("files left: %v", names)
	}
	if !slices.Equal(r.tool.events, []string{"stop", "kill"}) {
		t.Errorf("events %v", r.tool.events)
	}
}

func TestF26_dump_noRoomIsRefused(t *testing.T) {
	r := m26s8New(t, "postgres")
	r.write(t, "in.sql", "SELECT 1;\n")
	r.s.dumps.free = func(string) (uint64, error) { return uint64(dumpDiskReserve), nil }
	if _, err := r.call(t, false, r.conn, "out.sql"); m26s4Code(err) != "resource_exhausted" {
		t.Errorf("export: %v", err)
	}
	if _, err := r.call(t, true, r.conn, "in.sql"); m26s4Code(err) != "resource_exhausted" {
		t.Errorf("import: %v", err)
	}
	if len(r.tool.argvs) != 0 {
		t.Error("a program was started")
	}
}

func TestF26_dump_pathsAndExistingTargetAreRefused(t *testing.T) {
	r := m26s8New(t, "postgres")
	r.write(t, "there.sql", "keep")
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.sql"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths := []string{"../out.sql", "a/../../out.sql", filepath.ToSlash(filepath.Join(outside, "secret.sql"))}
	// Making a symlink needs a privilege on Windows; confine's own tests cover it there.
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(r.dir, "link")); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, "link/secret.sql")
	}
	for _, name := range paths {
		for _, isImport := range []bool{false, true} {
			if _, err := r.call(t, isImport, r.conn, name); m26s4Code(err) != "permission_denied" {
				t.Errorf("import %v of %s: %v", isImport, name, err)
			}
		}
	}
	if _, err := r.call(t, false, r.conn, "there.sql"); m26s4Code(err) != "conflict" {
		t.Errorf("an existing target: %v", err)
	}
	if _, err := r.call(t, false, r.conn, "out.txt"); m26s4Code(err) != "invalid_argument" {
		t.Errorf("another ending: %v", err)
	}
	if _, err := r.call(t, true, r.conn, "missing.sql"); m26s4Code(err) != "not_found" {
		t.Errorf("a missing file: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(r.dir, "there.sql")); err != nil || string(got) != "keep" {
		t.Error("the existing file changed")
	}
	if len(r.tool.argvs) != 0 {
		t.Error("a program was started")
	}
}

func TestF26_dump_oneJobAndCancelStopsTheProgramFirst(t *testing.T) {
	for _, isImport := range []bool{false, true} {
		r := m26s8New(t, "postgres")
		r.write(t, "in.sql", "SELECT 1;\n")
		r.tool.hang = true
		name := "out.sql"
		if isImport {
			name = "in.sql"
		}
		jobID, err := r.call(t, isImport, r.conn, name)
		if err != nil {
			t.Fatal(err)
		}
		<-r.tool.started
		if _, err := r.call(t, false, r.conn, "second.sql"); m26s4Code(err) != "conflict" {
			t.Errorf("a second job: %v", err)
		}
		if !r.jobs.Cancel(jobID) {
			t.Fatal("no job to cancel")
		}
		if e := r.finish(t); e.State != "failed" || e.Error == nil || *e.Error != "canceled" {
			t.Errorf("import %v: job %s", isImport, e.State)
		}
		if r.tool.closed || !slices.Equal(r.tool.events, []string{"stop", "kill"}) {
			t.Errorf("import %v: events %v, want the program ended before its input", isImport, r.tool.events)
		}
		if names := r.files(t, "."); !slices.Equal(names, []string{"in.sql"}) {
			t.Errorf("files %v", names)
		}
	}
}

func TestF26_import_canceledMySQLSaysItIsNotUndone(t *testing.T) {
	r := m26s8New(t, "mysql")
	r.write(t, "in.sql", "SELECT 1;\n")
	r.tool.hang = true
	jobID, err := r.call(t, true, r.conn, "in.sql")
	if err != nil {
		t.Fatal(err)
	}
	<-r.tool.started
	r.jobs.Cancel(jobID)
	const want = "The import was canceled. MySQL cannot undo an import, so the database may be partly changed."
	if e := r.finish(t); e.State != "failed" || e.Error == nil || *e.Error != want {
		t.Error("the message does not say that the import is not undone")
	}
}

func TestF26_dump_switchOff(t *testing.T) {
	r := m26s4New(t, nil, m26s4Entry("main", "postgres", "", 15432))
	req := &rpc.Request{Params: json.RawMessage(`{"connection_id":"x","path":"a.sql"}`), Principal: m26s8Caller{}}
	if _, err := r.s.exportDatabase(t.Context(), req); m26s4Code(err) != "unavailable" {
		t.Errorf("export: %v", err)
	}
	if _, err := r.s.importDatabase(t.Context(), req); m26s4Code(err) != "unavailable" {
		t.Errorf("import: %v", err)
	}
}
