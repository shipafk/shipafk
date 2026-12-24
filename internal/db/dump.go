// Export and import of local databases, run as jobs.
//
// The client programs run inside the database's container, so their version always matches
// the server's. The password reaches them through a short-lived env file, never through an
// argument. Every path of a request is resolved through confine in the main checkout.
//
// A client that reads the end of its input commits what it has. So an import that is canceled
// or cannot read its file first ends the program in the container and only then lets go of
// its input.

package db

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/status/doctor"
)

const (
	maxDumpBytes    = int64(2) << 30
	dumpDiskReserve = int64(1) << 30 // stays free on the disk
	dumpTailBytes   = 4 << 10
	dumpTailLines   = 5

	// dumpRunScript notes the process id and becomes the program. $0 is the pid file.
	dumpRunScript = `echo $$ >"$0" && exec "$@"`
	// dumpStopScript ends that process. It waits a moment for a program that is only starting.
	dumpStopScript = `i=0; while [ ! -s "$0" ] && [ "$i" -lt 50 ]; do sleep 0.1; i=$((i+1)); done; ` +
		`if [ -s "$0" ]; then read -r p <"$0"; kill -9 "$p" 2>/dev/null; fi; rm -f "$0"`

	mysqlNoUndo = "MySQL cannot undo an import, so the database may be partly changed."
)

var (
	errDumpRemote = connectionError("failed_precondition", "Only a local database can be exported or imported.")
	errDumpName   = connectionError("invalid_argument", "The name of an export ends in .sql.")
	errDumpExists = connectionError("conflict", "A file with this name already exists.")
	errDumpBusy   = connectionError("conflict", "This database already has an export or import running.")
	errDumpPath   = connectionError("permission_denied", "This path is not allowed in the project.")
	errDumpNoFile = connectionError("not_found", "This file does not exist.")
	errDumpBig    = connectionError("resource_exhausted", "A file to import can be 2 GiB at most.")
	errDumpDisk   = connectionError("resource_exhausted", "The server does not have enough free disk space.")
	errDumpFile   = connectionError("failed_precondition", "The file could not be written.")

	// Why a running program was ended.
	errDumpOutput = errors.New("db: the output could not be stored")
	errDumpRead   = errors.New("db: the file could not be read")
	errDumpFeed   = errors.New("db: the program stopped reading")
)

// dumpProcess is a started client program.
type dumpProcess struct {
	stdin io.WriteCloser // nil without input
	wait  func() int     // blocks until the program ended and its output is read
	kill  func()
}

// dumpState holds which database has a job running.
type dumpState struct {
	mu   sync.Mutex
	busy map[string]bool // by connection id

	// Replaced by tests; nil means the real program and the real disk.
	start func(argv []string, input bool, stdout, stderr io.Writer) (dumpProcess, error)
	free  func(path string) (uint64, error)
}

// close has nothing to end: the jobs belong to the job registry.
func (*dumpState) close() {}

func (d *dumpState) claim(connectionID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.busy[connectionID] {
		return false
	}
	if d.busy == nil {
		d.busy = map[string]bool{}
	}
	d.busy[connectionID] = true
	return true
}

func (d *dumpState) release(connectionID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.busy, connectionID)
}

// room is the free space beyond the reserve on the disk that holds dir.
func (d *dumpState) room(dir string) (int64, error) {
	read := d.free
	if read == nil {
		read = freeDisk
	}
	free, err := read(dir)
	if err != nil {
		return 0, errDumpDisk
	}
	if free <= uint64(dumpDiskReserve) {
		return 0, errDumpDisk
	}
	return int64(min(free-uint64(dumpDiskReserve), 1<<62)), nil
}

// freeDisk is the space this user can still write on the volume holding dir.
func freeDisk(dir string) (uint64, error) {
	env, err := doctor.SystemEnv()
	if err != nil {
		return 0, err
	}
	free, _, err := env.Disk(dir)
	return free, err
}

type jobAnswer struct {
	JobID string `json:"job_id"`
}

// dumpJob is what one export or import works with.
type dumpJob struct {
	connectionID, projectID    string
	program, container, engine string
	password                   string

	root   *confine.Root
	target string   // export: the file to make
	max    int64    // export: the most bytes it may have
	source *os.File // import: the file to read
	size   int64    // import: its size
}

func (j *dumpJob) close() {
	if j.source != nil {
		_ = j.source.Close()
	}
	if j.root != nil {
		_ = j.root.Close()
	}
}

// exportDatabase serves db.export.
func (s *Service) exportDatabase(ctx context.Context, req *rpc.Request) (any, error) {
	return s.startDump(ctx, req, false)
}

// importDatabase serves db.import.
func (s *Service) importDatabase(ctx context.Context, req *rpc.Request) (any, error) {
	return s.startDump(ctx, req, true)
}

// startDump checks everything that can be checked at once and then starts the job.
func (s *Service) startDump(ctx context.Context, req *rpc.Request, isImport bool) (any, error) {
	if !s.cfg.Features.On(feature.DB) || s.cfg.Jobs == nil || s.cfg.DataDir == "" {
		return nil, errUnavailable
	}
	var p struct {
		ConnectionID string `json:"connection_id"`
		Path         string `json:"path"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	caller, ok := req.Principal.(rpc.Caller)
	if !ok {
		return nil, errConnectionParams
	}
	if err := s.ensureLocal(); err != nil {
		return nil, err
	}
	row, err := s.connectionByID(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}
	if row.Kind != kindLocal {
		return nil, errDumpRemote
	}
	entry, err := s.entryOf(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}

	j := &dumpJob{connectionID: entry.connID, projectID: entry.projectID, container: entry.name, engine: entry.db.Engine}
	started := false
	defer func() {
		if !started {
			j.close()
		}
	}()
	dir, err := s.cfg.Project(ctx, entry.projectID)
	if err != nil {
		return nil, fmt.Errorf("db: find the project: %w", err)
	}
	if j.root, err = confine.OpenRoot(dir); err != nil {
		return nil, errDumpPath
	}
	if isImport {
		err = s.openSource(j, p.Path)
	} else {
		err = s.checkTarget(j, dir, p.Path)
	}
	if err != nil {
		return nil, err
	}

	if j.program, err = s.runtimeProgram(ctx); err != nil {
		return nil, err
	}
	found, err := s.inspectContainer(ctx, j.program, entry.name)
	switch {
	case err != nil:
		return nil, err
	case found == nil || !found.running:
		return nil, errNotRunning
	case !ours(found.labels, entry.projectID, entry.db.ID):
		return nil, errForeign
	}
	if j.password, _, err = s.localPassword(ctx, entry.projectID, entry.db.ID); err != nil {
		return nil, err
	}

	if !s.dumps.claim(j.connectionID) {
		return nil, errDumpBusy
	}
	jobID, err := s.cfg.Jobs.Start(caller.MemberID(), func(ctx context.Context, report func(job.Update)) error {
		defer s.dumps.release(j.connectionID)
		defer j.close()
		defer s.Use(j.projectID)() // the idle stop leaves the database alone
		if isImport {
			return s.runImport(ctx, j, report)
		}
		return s.runExport(ctx, j, report)
	})
	if err != nil {
		s.dumps.release(j.connectionID)
		return nil, errUnavailable
	}
	started = true
	return jobAnswer{JobID: jobID}, nil
}

// checkTarget refuses every target of an export but a new .sql file inside the project.
func (s *Service) checkTarget(j *dumpJob, dir, name string) error {
	if !strings.HasSuffix(name, ".sql") {
		return errDumpName
	}
	_, err := j.root.Lstat(name)
	switch {
	case err == nil:
		return errDumpExists
	case !errors.Is(err, fs.ErrNotExist):
		return errDumpPath
	}
	room, err := s.dumps.room(dir)
	if err != nil {
		return err
	}
	j.target, j.max = path.Clean(name), min(room, maxDumpBytes)
	return nil
}

// openSource opens the file of an import. The room is measured at the data folder, the
// closest this server knows to where the container keeps its data.
func (s *Service) openSource(j *dumpJob, name string) error {
	f, err := j.root.Open(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errDumpNoFile
	case err != nil:
		return errDumpPath
	}
	j.source = f
	st, err := f.Stat()
	if err != nil {
		return errDumpPath
	}
	if st.Size() > maxDumpBytes {
		return errDumpBig
	}
	room, err := s.dumps.room(s.cfg.DataDir)
	if err != nil {
		return err
	}
	if st.Size() > room {
		return errDumpDisk
	}
	j.size = st.Size()
	return nil
}

func exportCommand(engine string) []string {
	if engine == engineMySQL {
		// --no-tablespaces: the database's user may not read them, and they are not needed.
		return []string{"mysqldump", "--single-transaction", "--no-tablespaces",
			"--protocol=TCP", "-h", loopback, "-u", localUser, localUser}
	}
	return []string{"pg_dump", "--no-owner", "--no-privileges", "-w", "-h", loopback, "-U", localUser, "-d", localUser}
}

func importCommand(engine string) []string {
	if engine == engineMySQL {
		// --binary-mode also turns off the client's own commands, such as running a shell.
		return []string{"mysql", "--binary-mode", "--protocol=TCP", "-h", loopback, "-u", localUser, localUser}
	}
	// Terse errors do not repeat lines and row values of the file.
	return []string{"psql", "-v", "ON_ERROR_STOP=1", "--single-transaction", "-v", "VERBOSITY=terse",
		"--no-psqlrc", "--quiet", "-w", "-h", loopback, "-U", localUser, "-d", localUser}
}

func (s *Service) runExport(ctx context.Context, j *dumpJob, report func(job.Update)) error {
	report(job.Update{Phase: "export"})
	dir := path.Dir(j.target)
	if err := makeFolders(j.root, dir); err != nil {
		return errDumpFile
	}
	tmp := path.Join(dir, "."+brand.Slug+"-"+s.cfg.IDs.ULID()+".part")
	f, err := j.root.Create(tmp, 0o600)
	if err != nil {
		return errDumpFile
	}
	renamed := false
	defer func() {
		_ = f.Close()
		if !renamed {
			_ = j.root.Remove(tmp)
		}
	}()

	sink := &dumpSink{w: f, max: j.max, report: report, failed: make(chan struct{})}
	errs := &tailBuffer{}
	code, err := s.stream(ctx, j, exportCommand(j.engine), sink, errs, sink.failed, nil)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// The program may have ended before the failure of the sink was noticed.
	if sink.err != nil {
		return sink.err
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return toolError("The export failed.", errs, j.password)
	}
	if f.Sync() != nil || f.Close() != nil {
		return errDumpFile
	}
	// Rename replaces, so the name is looked at again.
	if _, err := j.root.Lstat(j.target); !errors.Is(err, fs.ErrNotExist) {
		return errDumpExists
	}
	if err := j.root.Rename(tmp, j.target); err != nil {
		return errDumpFile
	}
	renamed = true
	return nil
}

func (s *Service) runImport(ctx context.Context, j *dumpJob, report func(job.Update)) error {
	report(job.Update{Phase: "import"})
	undone := "The changes of this import were rolled back."
	if j.engine == engineMySQL {
		undone = mysqlNoUndo
	}
	errs := &tailBuffer{}
	code, err := s.stream(ctx, j, importCommand(j.engine), io.Discard, errs, nil, report)
	switch {
	case ctx.Err() != nil && j.engine == engineMySQL:
		// Not the context's error: the job would report only "canceled".
		return connectionError("failed_precondition", "The import was canceled. "+mysqlNoUndo)
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, errDumpRead):
		return connectionError("failed_precondition", "The file could not be read to its end. "+undone)
	case code > 0:
		return toolError("The import failed. "+undone, errs, j.password)
	case err != nil && !errors.Is(err, errDumpFeed):
		return err // the program did not start
	case err != nil || code != 0:
		return toolError("The import failed. "+undone, errs, j.password)
	}
	return nil
}

// stream runs command in the container and returns its exit code. For an import, report is
// not nil and j.source is the input. A canceled ctx, a failed output or a file that cannot
// be read ends the program in the container first.
func (s *Service) stream(ctx context.Context, j *dumpJob, command []string, stdout, stderr io.Writer,
	failed <-chan struct{}, report func(job.Update)) (int, error) {
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	envFile, err := s.passwordFile(j.engine, j.password)
	if err != nil {
		return -1, errDumpFile
	}
	defer func() { _ = os.Remove(envFile) }()

	input := report != nil
	pidFile := "/tmp/" + brand.Slug + "-dump-" + s.cfg.IDs.ULID() + ".pid"
	argv := []string{j.program, "exec"}
	if input {
		argv = append(argv, "-i")
	}
	argv = append(argv, "--env-file", envFile, j.container, "sh", "-c", dumpRunScript, pidFile)
	argv = append(argv, command...)

	start := s.dumps.start
	if start == nil {
		start = startDumpProcess
	}
	proc, err := start(argv, input, stdout, stderr)
	if err != nil {
		return -1, errContainer
	}
	exited := make(chan int, 1)
	go func() { exited <- proc.wait() }()

	var fed chan error
	if input {
		fed = make(chan error, 1)
		src := &sourceReader{r: io.LimitReader(j.source, j.size), size: j.size, report: report}
		go func() { fed <- feed(proc.stdin, src) }()
	}

	// The calls into the container also run when ctx has ended.
	cleanup := context.WithoutCancel(ctx)
	abort := func(cause error) (int, error) {
		_, _ = s.command(cleanup, queryTimeout, j.program, "exec", j.container, "sh", "-c", dumpStopScript, pidFile)
		proc.kill()
		<-exited
		if fed != nil {
			<-fed
		}
		return -1, cause
	}
	var feedErr error
	for {
		select {
		case <-ctx.Done():
			return abort(ctx.Err())
		case <-failed:
			return abort(errDumpOutput)
		case err := <-fed:
			fed = nil
			if errors.Is(err, errDumpRead) {
				return abort(err)
			}
			feedErr = err
		case code := <-exited:
			if fed != nil {
				feedErr = <-fed
			}
			_, _ = s.command(cleanup, queryTimeout, j.program, "exec", j.container, "rm", "-f", pidFile)
			return code, feedErr
		}
	}
}

// feed copies the whole file to the program and only then closes its input.
func feed(stdin io.WriteCloser, src *sourceReader) error {
	n, err := io.Copy(stdin, src)
	switch {
	case src.err != nil || (err == nil && n != src.size):
		return errDumpRead
	case err != nil:
		return errDumpFeed
	}
	_ = stdin.Close() // fails when the program has ended already, which its exit code tells
	return nil
}

// passwordFile writes the env file of one exec call, which only this user can read. It lies
// in the folder that ensureLocal empties before anything is written to it.
func (s *Service) passwordFile(engine, password string) (string, error) {
	dir := filepath.Join(s.cfg.DataDir, envDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "*.env") // mode 0600
	if err != nil {
		return "", err
	}
	name := "PGPASSWORD"
	if engine == engineMySQL {
		name = "MYSQL_PWD"
	}
	_, err = f.WriteString(name + "=" + password + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// startDumpProcess starts the container program for a stream. The caller waits for it.
func startDumpProcess(argv []string, input bool, stdout, stderr io.Writer) (dumpProcess, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, brand.EnvPrefix) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = pipeWait
	var p dumpProcess
	if input {
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return dumpProcess{}, err
		}
		p.stdin = stdin
	}
	if err := cmd.Start(); err != nil {
		return dumpProcess{}, err
	}
	p.wait = func() int {
		// A cut-off output is a failure even when the program itself succeeded.
		if err := cmd.Wait(); errors.Is(err, exec.ErrWaitDelay) {
			return -1
		}
		return cmd.ProcessState.ExitCode()
	}
	p.kill = func() { _ = cmd.Process.Kill() }
	return p, nil
}

func makeFolders(root *confine.Root, dir string) error {
	if dir == "." {
		return nil
	}
	made := ""
	for part := range strings.SplitSeq(dir, "/") {
		made = path.Join(made, part)
		if err := root.Mkdir(made, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// dumpSink writes an export to its file and reports the bytes. After a failure it closes
// failed once and drops what follows, so that the program is never blocked.
type dumpSink struct {
	w      io.Writer
	n, max int64
	report func(job.Update)
	err    error
	failed chan struct{}
}

func (w *dumpSink) Write(p []byte) (int, error) {
	if w.err != nil {
		return len(p), nil
	}
	if int64(len(p)) > w.max-w.n {
		w.err = connectionError("resource_exhausted",
			"The export was stopped: it is larger than 2 GiB or than the free disk space allows.")
	} else if n, err := w.w.Write(p); err != nil {
		w.err = errDumpFile
	} else {
		w.n += int64(n)
		w.report(job.Update{Phase: "export", Message: fmt.Sprintf("%d bytes", w.n)})
		return len(p), nil
	}
	close(w.failed)
	return len(p), nil
}

// sourceReader reads an import's file, reports the bytes and keeps a read failure apart
// from a failure to write to the program.
type sourceReader struct {
	r       io.Reader
	n, size int64
	report  func(job.Update)
	err     error
}

func (r *sourceReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	if n > 0 {
		r.n += int64(n)
		pct := int(r.n * 100 / r.size)
		r.report(job.Update{Phase: "import", Pct: &pct, Message: fmt.Sprintf("%d of %d bytes", r.n, r.size)})
	}
	return n, err
}

// tailBuffer keeps the last dumpTailBytes of what is written to it.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - dumpTailBytes; over > 0 {
		t.b = t.b[over:]
	}
	return len(p), nil
}

// toolError is what failed, followed by the last lines of the program, without the password.
func toolError(what string, errs *tailBuffer, password string) error {
	var lines []string
	for _, line := range bytes.Split(errs.b, []byte("\n")) {
		if text := cleanDriverText(errors.New(string(bytes.TrimSpace(line))), password); text != "" {
			lines = append(lines, text)
		}
	}
	lines = lines[max(0, len(lines)-dumpTailLines):]
	return connectionError("failed_precondition", strings.Join(append([]string{what}, lines...), "\n"))
}
