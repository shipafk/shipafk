// Local databases: one container per entry of the project file.
//
// Docker or Podman is driven through its command line. A container or volume is touched only
// when it carries the labels of this product, project and database. No volume is ever
// deleted. A password reaches the program in a short-lived env file, never in an argument,
// and no output of the program is logged or returned, because it can hold the password.

package db

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/vault"
)

// The images of an entry that names none. docs/VERSIONS.md records the same tags.
const (
	defaultPostgresImage = "postgres:19.0"
	defaultMySQLImage    = "mysql:9.7.4.1"
)

const (
	labelProduct  = brand.Slug + ".product"
	labelProject  = brand.Slug + ".project"
	labelDatabase = brand.Slug + ".database"
	labelImage    = brand.Slug + ".image" // on the volume: the image that made the data

	localUser   = "app" // the user and the database of every local database
	localHost   = "127.0.0.1"
	memoryLimit = "1g"
	envDirName  = "db-local-env" // below the data folder
	secretKey   = "db.local."    // then the id of the entry, in the project's scope

	idleStop     = 30 * time.Minute
	idleEvery    = time.Minute
	readyWait    = 60 * time.Second
	readyEvery   = 500 * time.Millisecond
	pingTimeout  = 5 * time.Second
	shortTimeout = 30 * time.Second // version, info, inspect, create, stop, remove
	runTimeout   = 15 * time.Minute // run, which may pull the image first
	pipeWait     = 2 * time.Second
	maxOutput    = 256 << 10
	portTries    = 100
)

// The states of a local database, as db.local.* reports them.
const (
	localRunning  = "running"
	localStarting = "starting"
	localStopped  = "stopped"
)

const serverError = -32000

var (
	errRuntime = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "No container runtime answers on this server. Set up the containers integration (Docker or Podman)."}
	errForeign = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "A container or volume with this database's name exists and was not made by this server."}
	errImage = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "The image of this database is not a valid image name."}
	errNoPort = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "No free port was found for this database."}
	errContainer = &rpc.Error{Code: serverError, DataCode: "failed_precondition",
		Message: "The container runtime could not complete this."}
	errNoDatabase = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This database does not exist."}
	errNotLocal   = &rpc.Error{Code: serverError, DataCode: "invalid_argument",
		Message: "This connection is not a local database."}
)

var (
	dockerVersion = regexp.MustCompile(`Docker version \d+\.\d+\.\d+`)
	podmanVersion = regexp.MustCompile(`podman version \d+\.\d+\.\d+`)
	imageName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,254}$`)
	envName       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// LocalInfo is the state of a local database, as db.local.* returns it.
type LocalInfo struct {
	State string `json:"state"`
	Port  *int   `json:"port"`
}

// cmdResult is what one run of the container program left behind.
type cmdResult struct {
	stdout, stderr string
	exit           int
}

// localState holds which local databases are in use and when they were last used.
type localState struct {
	mu     sync.Mutex
	dbs    map[string]*localDB  // by container name
	holds  map[string]int       // running sessions, actions and consoles, by project
	used   map[string]time.Time // last use, by project
	ctx    context.Context      // of the background work
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed bool

	rows  sync.Mutex // making the rows of the entries
	ports sync.Mutex // choosing a port

	// Replaced by tests; nil means the real program and a real connection.
	run  func(ctx context.Context, argv []string) (cmdResult, error)
	ping func(ctx context.Context, c Conn) error
}

// localDB is one container. op serialises start and stop; localState.mu guards the rest.
type localDB struct {
	op sync.Mutex

	projectID, dbID, name string

	port     int
	starting bool // a start runs in the background
	ready    bool // a real connection worked
	tracked  bool // the container may run, so the idle stop watches it
	cancel   context.CancelFunc
	done     chan struct{}
}

// close ends the background work. The containers stay as they are.
func (l *localState) close() {
	l.mu.Lock()
	l.closed = true
	if l.cancel != nil {
		l.cancel()
	}
	l.mu.Unlock()
	l.wg.Wait()
}

// ensureLocal starts the idle stop on first use.
func (s *Service) ensureLocal() error {
	l := &s.local
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errUnavailable
	}
	if l.ctx != nil {
		return nil
	}
	l.dbs, l.holds, l.used = map[string]*localDB{}, map[string]int{}, map[string]time.Time{}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	if s.cfg.DataDir != "" {
		// An env file that an earlier daemon could not delete.
		_ = os.RemoveAll(filepath.Join(s.cfg.DataDir, envDirName))
	}
	ticker := s.cfg.Clock.NewTicker(idleEvery)
	ctx := l.ctx
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C():
				s.reapIdle(ctx)
			}
		}
	}()
	return nil
}

// localEntry is one entry of the project file with its row.
type localEntry struct {
	projectID, connID, name string
	db                      project.Database
}

// SyncLocal makes the row of every database of the project file and returns their
// connection ids in the order of the file.
func (s *Service) SyncLocal(ctx context.Context, projectID string) ([]string, error) {
	if !s.cfg.Features.On(feature.DB) {
		return nil, errUnavailable
	}
	entries, err := s.localEntries(ctx, projectID)
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.connID
	}
	return ids, err
}

func (s *Service) localEntries(ctx context.Context, projectID string) ([]localEntry, error) {
	if s.cfg.Project == nil || s.cfg.Vault == nil {
		return nil, errUnavailable
	}
	dir, err := s.cfg.Project(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("db: find the project: %w", err)
	}
	settings := project.LoadSettings(dir, s.log)
	s.local.rows.Lock()
	defer s.local.rows.Unlock()
	var out []localEntry
	for _, d := range settings.Databases {
		e := localEntry{projectID: projectID, name: brand.Slug + "-" + projectID + "-" + d.ID, db: d}
		if e.connID, err = s.localRow(ctx, e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// localRow returns the id of the entry's row, which it makes when there is none.
func (s *Service) localRow(ctx context.Context, e localEntry) (string, error) {
	var connID string
	err := s.cfg.DB.QueryRowContext(ctx,
		`SELECT id FROM db_connections WHERE project_id = ? AND kind = 'local' AND container = ?`,
		e.projectID, e.name).Scan(&connID)
	if err == nil {
		// The file may have changed the entry. An entry without an image keeps the row's.
		_, err = s.cfg.DB.ExecContext(ctx,
			`UPDATE db_connections SET engine = ?, image = COALESCE(NULLIF(?, ''), image) WHERE id = ?`,
			e.db.Engine, e.db.Image, connID)
		if err != nil {
			return "", fmt.Errorf("db: update a local database: %w", err)
		}
		return connID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("db: read a local database: %w", err)
	}
	_, secretID, err := s.localPassword(ctx, e.projectID, e.db.ID)
	if err != nil {
		return "", err
	}
	name := e.db.ID
	var taken int
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM db_connections WHERE project_id = ? AND name = ?`,
		e.projectID, name).Scan(&taken); err != nil {
		return "", fmt.Errorf("db: read a local database: %w", err)
	}
	if taken > 0 {
		name += " (local)"
	}
	image := e.db.Image
	if image == "" {
		image = defaultImage(e.db.Engine)
	}
	connID = s.cfg.IDs.ULID()
	_, err = s.cfg.DB.ExecContext(ctx, `INSERT INTO db_connections
		(id, project_id, name, engine, kind, host, database, username, secret_id, ssl_mode, read_only, container, image, created_at)
		VALUES (?, ?, ?, ?, 'local', ?, ?, ?, ?, 'disable', 0, ?, ?, ?)`,
		connID, e.projectID, name, e.db.Engine, localHost, localUser, localUser, secretID, e.name, image,
		s.cfg.Clock.Now().UnixMilli())
	if err != nil {
		return "", fmt.Errorf("db: store a local database: %w", err)
	}
	return connID, nil
}

// localPassword returns the password of a database and its id in the vault. It makes one
// only when there is none, because the volume keeps the one it was made with.
func (s *Service) localPassword(ctx context.Context, projectID, dbID string) (password, secretID string, err error) {
	values, err := s.cfg.Vault.Values(ctx, vault.Scope("project"), projectID)
	if err != nil {
		return "", "", fmt.Errorf("db: read the database password: %w", err)
	}
	password = values[secretKey+dbID]
	if password == "" {
		var b [24]byte
		_, _ = rand.Read(b[:]) // never fails
		password = hex.EncodeToString(b[:])
	}
	// Put is the one call that answers with the id. With the same value it changes nothing else.
	secretID, err = s.cfg.Vault.Put(ctx, vault.Scope("project"), projectID, secretKey+dbID, password)
	if err != nil {
		return "", "", fmt.Errorf("db: store the database password: %w", err)
	}
	return password, secretID, nil
}

// entryOf returns the entry behind a connection id.
func (s *Service) entryOf(ctx context.Context, connectionID string) (localEntry, error) {
	var projectID, kind string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT project_id, kind FROM db_connections WHERE id = ?`, connectionID).
		Scan(&projectID, &kind)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return localEntry{}, errNoDatabase
	case err != nil:
		return localEntry{}, fmt.Errorf("db: read a connection: %w", err)
	case kind != "local":
		return localEntry{}, errNotLocal
	}
	entries, err := s.localEntries(ctx, projectID)
	if err != nil {
		return localEntry{}, err
	}
	for _, e := range entries {
		if e.connID == connectionID {
			return e, nil
		}
	}
	return localEntry{}, errNoDatabase // the entry left the project file
}

// StartLocal starts the database of a connection. It answers "starting" until a real
// connection works.
func (s *Service) StartLocal(ctx context.Context, connectionID string) (LocalInfo, error) {
	if !s.cfg.Features.On(feature.DB) {
		return LocalInfo{}, errUnavailable
	}
	if err := s.ensureLocal(); err != nil {
		return LocalInfo{}, err
	}
	e, err := s.entryOf(ctx, connectionID)
	if err != nil {
		return LocalInfo{}, err
	}
	return s.startEntry(ctx, e)
}

// StartProject starts every database of a project, as a session or an action does when it
// starts. When it returns, LocalEnv has the real ports. With the switch off it does nothing.
func (s *Service) StartProject(ctx context.Context, projectID string) error {
	if !s.cfg.Features.On(feature.DB) {
		return nil
	}
	if err := s.ensureLocal(); err != nil {
		return err
	}
	entries, err := s.localEntries(ctx, projectID)
	if err != nil {
		return err
	}
	var first error
	for _, e := range entries {
		if _, err := s.startEntry(ctx, e); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// Use keeps the databases of a project awake until done is called: for a session, an action
// or a console. done may be called more than once.
func (s *Service) Use(projectID string) (done func()) {
	if !s.cfg.Features.On(feature.DB) || s.ensureLocal() != nil {
		return func() {}
	}
	l := &s.local
	change := func(by int) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.holds[projectID] += by
		l.used[projectID] = s.cfg.Clock.Now()
	}
	change(1)
	return sync.OnceFunc(func() { change(-1) })
}

// localDBOf returns the state of an entry's container, which it makes when there is none.
func (s *Service) localDBOf(projectID, dbID, name string) *localDB {
	l := &s.local
	l.mu.Lock()
	defer l.mu.Unlock()
	d := l.dbs[name]
	if d == nil {
		d = &localDB{projectID: projectID, dbID: dbID, name: name}
		l.dbs[name] = d
	}
	return d
}

func (s *Service) startEntry(ctx context.Context, e localEntry) (LocalInfo, error) {
	d := s.localDBOf(e.projectID, e.db.ID, e.name)
	d.op.Lock()
	defer d.op.Unlock()
	l := &s.local
	l.mu.Lock()
	l.used[e.projectID] = s.cfg.Clock.Now()
	starting, port := d.starting, d.port
	l.mu.Unlock()
	if starting {
		return info(localStarting, port), nil
	}

	program, err := s.runtimeProgram(ctx)
	if err != nil {
		return LocalInfo{}, err
	}
	found, err := s.inspectContainer(ctx, program, e.name)
	if err != nil {
		return LocalInfo{}, err
	}
	if found != nil && !ours(found.labels, e.projectID, e.db.ID) {
		return LocalInfo{}, errForeign
	}
	password, secretID, err := s.localPassword(ctx, e.projectID, e.db.ID)
	if err != nil {
		return LocalInfo{}, err
	}
	conn := localConn(e.projectID, e.db.Engine, password)

	if found != nil && found.running {
		if err := s.setRow(ctx, e.connID, found.port, found.image, secretID); err != nil {
			return LocalInfo{}, err
		}
		conn.Port = found.port
		l.mu.Lock()
		d.port, d.tracked = found.port, true
		ready := d.ready
		l.mu.Unlock()
		if ready || s.pingLocal(ctx, conn) == nil {
			l.mu.Lock()
			d.ready = true
			l.mu.Unlock()
			return info(localRunning, found.port), nil
		}
		s.background(d, func(ctx context.Context) { s.waitReady(ctx, d, conn) })
		return info(localStarting, found.port), nil
	}
	if found != nil {
		// A stopped container keeps its old port and image. The data is in the volume.
		if _, err := s.command(ctx, shortTimeout, program, "rm", e.name); err != nil {
			return LocalInfo{}, err
		}
	}

	volume, err := s.inspectVolume(ctx, program, e.name)
	if err != nil {
		return LocalInfo{}, err
	}
	if volume != nil && !ours(volume.labels, e.projectID, e.db.ID) {
		return LocalInfo{}, errForeign
	}
	image := e.db.Image
	if image == "" && volume != nil {
		image = volume.labels[labelImage]
	}
	if image == "" {
		image = defaultImage(e.db.Engine)
	}
	if !imageName.MatchString(image) {
		return LocalInfo{}, errImage
	}

	l.ports.Lock()
	defer l.ports.Unlock()
	port, err = s.freePort(d, e.db)
	if err != nil {
		return LocalInfo{}, err
	}
	if err := s.setRow(ctx, e.connID, port, image, secretID); err != nil {
		return LocalInfo{}, err
	}
	conn.Port = port
	l.mu.Lock()
	d.port, d.ready, d.tracked = port, false, true
	l.mu.Unlock()
	create := volume == nil
	s.background(d, func(ctx context.Context) {
		if create {
			args := append([]string{"volume", "create"}, labelArgs(e.projectID, e.db.ID)...)
			args = append(args, "--label", labelImage+"="+image, e.name)
			if _, err := s.command(ctx, shortTimeout, program, args...); err != nil {
				s.log.Warn("db: a local database did not start", "step", "volume")
				return
			}
		}
		if err := s.runContainer(ctx, program, e, image, port, password); err != nil {
			s.log.Warn("db: a local database did not start", "step", "run")
			return
		}
		s.waitReady(ctx, d, conn)
	})
	return info(localStarting, port), nil
}

// background runs work as the start of d. A stop cancels it and waits for it, and so does
// close.
func (s *Service) background(d *localDB, work func(context.Context)) {
	l := &s.local
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	ctx, cancel := context.WithCancel(l.ctx)
	done := make(chan struct{})
	d.starting, d.cancel, d.done = true, cancel, done
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer cancel()
		work(ctx)
		l.mu.Lock()
		d.starting = false
		l.mu.Unlock()
		close(done)
	}()
}

// waitReady tries a real connection for up to readyWait. A database that is not ready by
// then keeps running, so that a first initialisation is never cut off half way; it stays
// "starting" until a connection works or the idle stop ends it.
func (s *Service) waitReady(ctx context.Context, d *localDB, conn Conn) {
	deadline := s.cfg.Clock.Now().Add(readyWait)
	for ctx.Err() == nil {
		if s.pingLocal(ctx, conn) == nil {
			s.local.mu.Lock()
			d.ready = true
			s.local.mu.Unlock()
			return
		}
		if !s.cfg.Clock.Now().Before(deadline) {
			s.log.Warn("db: a local database is not ready yet")
			return
		}
		timer := s.cfg.Clock.NewTimer(readyEvery)
		select {
		case <-ctx.Done():
		case <-timer.C():
		}
		timer.Stop()
	}
}

// runContainer starts the container with the password in an env file that only this user
// can read and that is gone when the call returns.
func (s *Service) runContainer(ctx context.Context, program string, e localEntry, image string, port int, password string) error {
	if s.cfg.DataDir == "" {
		return errors.New("db: no data folder")
	}
	dir := filepath.Join(s.cfg.DataDir, envDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "*.env") // mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	vars := "POSTGRES_USER=" + localUser + "\nPOSTGRES_DB=" + localUser + "\nPOSTGRES_PASSWORD=" + password + "\n"
	if e.db.Engine == engineMySQL {
		vars = "MYSQL_USER=" + localUser + "\nMYSQL_DATABASE=" + localUser + "\nMYSQL_PASSWORD=" + password +
			"\nMYSQL_RANDOM_ROOT_PASSWORD=yes\n"
	}
	_, err = f.WriteString(vars)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	args := append([]string{"run", "--detach", "--name", e.name}, labelArgs(e.projectID, e.db.ID)...)
	args = append(args,
		"--volume", e.name+":"+mountPath(e.db.Engine, image),
		"--publish", localHost+":"+strconv.Itoa(port)+":"+strconv.Itoa(innerPort(e.db.Engine)),
		"--memory", memoryLimit,
		"--env-file", f.Name(),
		image)
	_, err = s.command(ctx, runTimeout, program, args...)
	return err
}

// StopLocal stops the database of a connection. Its data stays.
func (s *Service) StopLocal(ctx context.Context, connectionID string) (LocalInfo, error) {
	if !s.cfg.Features.On(feature.DB) {
		return LocalInfo{}, errUnavailable
	}
	if err := s.ensureLocal(); err != nil {
		return LocalInfo{}, err
	}
	e, err := s.entryOf(ctx, connectionID)
	if err != nil {
		return LocalInfo{}, err
	}
	d := s.localDBOf(e.projectID, e.db.ID, e.name)
	d.op.Lock()
	defer d.op.Unlock()
	if err := s.stopContainer(ctx, d); err != nil {
		return LocalInfo{}, err
	}
	port, err := s.rowPort(ctx, connectionID)
	return info(localStopped, port), err
}

// stopContainer stops d's container when it runs and is ours. The caller holds d.op.
func (s *Service) stopContainer(ctx context.Context, d *localDB) error {
	l := &s.local
	l.mu.Lock()
	starting, cancel, done := d.starting, d.cancel, d.done
	l.mu.Unlock()
	if starting {
		cancel()
		<-done
	}
	program, err := s.runtimeProgram(ctx)
	if err != nil {
		return err
	}
	found, err := s.inspectContainer(ctx, program, d.name)
	if err != nil {
		return err
	}
	if found != nil && !ours(found.labels, d.projectID, d.dbID) {
		return errForeign
	}
	if found != nil && found.running {
		if _, err := s.command(ctx, shortTimeout+10*time.Second, program, "stop", "-t", "30", d.name); err != nil {
			return err
		}
	}
	l.mu.Lock()
	d.ready, d.tracked = false, false
	l.mu.Unlock()
	return nil
}

// reapIdle stops every database of a project that nothing has used for idleStop.
func (s *Service) reapIdle(ctx context.Context) {
	if !s.cfg.Features.On(feature.DB) {
		return
	}
	l := &s.local
	idle := func(d *localDB) bool { // under l.mu
		return d.tracked && !d.starting && l.holds[d.projectID] == 0 &&
			s.cfg.Clock.Now().Sub(l.used[d.projectID]) >= idleStop
	}
	var due []*localDB
	l.mu.Lock()
	for _, d := range l.dbs {
		if idle(d) {
			due = append(due, d)
		}
	}
	l.mu.Unlock()
	for _, d := range due {
		d.op.Lock()
		l.mu.Lock()
		still := idle(d)
		l.mu.Unlock()
		if still {
			if err := s.stopContainer(ctx, d); err != nil {
				s.log.Warn("db: an idle database was not stopped") // tried again at the next tick
			}
		}
		d.op.Unlock()
	}
}

// LocalStatus is the state of the database of a connection, as the program reports it.
func (s *Service) LocalStatus(ctx context.Context, connectionID string) (LocalInfo, error) {
	if !s.cfg.Features.On(feature.DB) {
		return LocalInfo{}, errUnavailable
	}
	if err := s.ensureLocal(); err != nil {
		return LocalInfo{}, err
	}
	e, err := s.entryOf(ctx, connectionID)
	if err != nil {
		return LocalInfo{}, err
	}
	d := s.localDBOf(e.projectID, e.db.ID, e.name)
	l := &s.local
	l.mu.Lock()
	starting, port := d.starting, d.port
	l.mu.Unlock()
	if starting {
		return info(localStarting, port), nil
	}
	program, err := s.runtimeProgram(ctx)
	if err != nil {
		return LocalInfo{}, err
	}
	found, err := s.inspectContainer(ctx, program, e.name)
	if err != nil {
		return LocalInfo{}, err
	}
	if found != nil && !ours(found.labels, e.projectID, e.db.ID) {
		return LocalInfo{}, errForeign
	}
	if found == nil || !found.running {
		port, err := s.rowPort(ctx, connectionID)
		return info(localStopped, port), err
	}
	ready := s.adopt(d, found.port)
	if !ready {
		password, _, err := s.localPassword(ctx, e.projectID, e.db.ID)
		if err != nil {
			return LocalInfo{}, err
		}
		conn := localConn(e.projectID, e.db.Engine, password)
		conn.Port = found.port
		if s.pingLocal(ctx, conn) != nil {
			return info(localStarting, found.port), nil
		}
		l.mu.Lock()
		d.ready = true
		l.mu.Unlock()
	}
	return info(localRunning, found.port), nil
}

// adopt puts a running container under the idle stop and says whether it is known ready.
func (s *Service) adopt(d *localDB, port int) bool {
	l := &s.local
	l.mu.Lock()
	defer l.mu.Unlock()
	d.port, d.tracked = port, true
	if l.used[d.projectID].IsZero() {
		l.used[d.projectID] = s.cfg.Clock.Now()
	}
	return d.ready
}

// ResumeLocal puts the containers that an earlier daemon left running under the idle stop.
// The daemon calls it once after it starts. With the switch off it does nothing.
func (s *Service) ResumeLocal(ctx context.Context) error {
	if !s.cfg.Features.On(feature.DB) {
		return nil
	}
	rows, err := s.cfg.DB.QueryContext(ctx,
		`SELECT project_id, container FROM db_connections WHERE kind = 'local' AND container IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("db: read the local databases: %w", err)
	}
	defer rows.Close()
	var all [][2]string
	for rows.Next() {
		var r [2]string
		if err := rows.Scan(&r[0], &r[1]); err != nil {
			return fmt.Errorf("db: read the local databases: %w", err)
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil || len(all) == 0 {
		return err
	}
	if err := s.ensureLocal(); err != nil {
		return err
	}
	program, err := s.runtimeProgram(ctx)
	if err != nil {
		return err
	}
	for _, r := range all {
		projectID, name := r[0], r[1]
		dbID, ok := strings.CutPrefix(name, brand.Slug+"-"+projectID+"-")
		if !ok {
			continue
		}
		found, err := s.inspectContainer(ctx, program, name)
		if err != nil {
			return err
		}
		if found != nil && found.running && ours(found.labels, projectID, dbID) {
			s.adopt(s.localDBOf(projectID, dbID, name), found.port)
		}
	}
	return nil
}

// LocalEnv fills the templates of the project's databases with user, password, port and
// database, URL-escaped. A database that never got a port adds nothing. With the switch
// off it returns nothing.
func (s *Service) LocalEnv(ctx context.Context, projectID string) (map[string]string, error) {
	if !s.cfg.Features.On(feature.DB) {
		return nil, nil
	}
	entries, err := s.localEntries(ctx, projectID)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, e := range entries {
		port, err := s.rowPort(ctx, e.connID)
		if err != nil {
			return nil, err
		}
		if port == 0 {
			continue
		}
		password, _, err := s.localPassword(ctx, projectID, e.db.ID)
		if err != nil {
			return nil, err
		}
		fill := strings.NewReplacer(
			"{user}", url.QueryEscape(localUser),
			"{password}", url.QueryEscape(password),
			"{port}", strconv.Itoa(port),
			"{database}", url.PathEscape(localUser),
		)
		for name, template := range e.db.Env {
			// The brand's own variables are the daemon's: a project file cannot set one.
			if envName.MatchString(name) && !strings.HasPrefix(strings.ToUpper(name), brand.EnvPrefix) {
				env[name] = fill.Replace(template)
			}
		}
	}
	return env, nil
}

func (s *Service) setRow(ctx context.Context, connID string, port int, image, secretID string) error {
	_, err := s.cfg.DB.ExecContext(ctx, `UPDATE db_connections SET port = ?, image = ?, secret_id = ? WHERE id = ?`,
		port, image, secretID, connID)
	if err != nil {
		return fmt.Errorf("db: store the port: %w", err)
	}
	return nil
}

// rowPort is the port in the row, 0 when it has none.
func (s *Service) rowPort(ctx context.Context, connID string) (int, error) {
	var port sql.NullInt64
	if err := s.cfg.DB.QueryRowContext(ctx, `SELECT port FROM db_connections WHERE id = ?`, connID).Scan(&port); err != nil {
		return 0, fmt.Errorf("db: read the port: %w", err)
	}
	return int(port.Int64), nil
}

// freePort is the declared port, or the next one that nothing listens on and no other
// database of this server holds. The caller holds localState.ports.
func (s *Service) freePort(d *localDB, entry project.Database) (int, error) {
	first := entry.Port
	if first == 0 {
		first = innerPort(entry.Engine)
	}
	held := map[int]bool{}
	s.local.mu.Lock()
	for _, other := range s.local.dbs {
		if other != d && other.tracked {
			held[other.port] = true
		}
	}
	s.local.mu.Unlock()
	for port := first; port < first+portTries && port <= 65535; port++ {
		if !held[port] && portIsFree(port) {
			return port, nil
		}
	}
	return 0, errNoPort
}

// portIsFree asks twice: some systems allow a listener on the loopback address beside one
// on all addresses, and only the dial finds that one.
func portIsFree(port int) bool {
	addr := net.JoinHostPort(localHost, strconv.Itoa(port))
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		return false
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	return ln.Close() == nil
}

// runtimeProgram is "docker", else "podman", chosen as the containers integration chooses:
// a docker that is installed but does not answer is not replaced by Podman.
func (s *Service) runtimeProgram(ctx context.Context) (string, error) {
	version := func(program string) string {
		r, err := s.exec(ctx, shortTimeout, program, "--version")
		if err != nil || r.exit != 0 {
			return ""
		}
		return r.stdout
	}
	program, isPodman := "docker", false
	docker := version("docker")
	if !dockerVersion.MatchString(docker) {
		switch {
		case podmanVersion.MatchString(version("podman")):
			program, isPodman = "podman", true
		case podmanVersion.MatchString(docker): // a docker command that is really Podman
			isPodman = true
		default:
			return "", errRuntime
		}
	}
	format := "{{.ServerVersion}}"
	if isPodman {
		format = "{{.Version.Version}}"
	}
	r, err := s.exec(ctx, shortTimeout, program, "info", "--format", format)
	if err != nil || r.exit != 0 {
		return "", errRuntime
	}
	return program, nil
}

// RunningContainers counts the running containers that carry this product's label. It is 0
// when no container program answers, and an error when ctx ends or the program fails.
func (s *Service) RunningContainers(ctx context.Context) (int, error) {
	program, err := s.runtimeProgram(ctx)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, nil
	}
	r, err := s.command(ctx, shortTimeout, program, "ps", "--quiet", "--filter", "label="+labelProduct+"="+brand.Slug)
	if err != nil {
		return 0, err
	}
	return len(strings.Fields(r.stdout)), nil
}

// inspected is what inspect says about a container or a volume.
type inspected struct {
	labels  map[string]string
	running bool
	port    int    // the published port, 0 for a volume
	image   string // of a container
}

// inspect returns the JSON of one object, or nil when there is none of that name.
func (s *Service) inspect(ctx context.Context, program, kind, name string, into any) (bool, error) {
	r, err := s.exec(ctx, shortTimeout, program, kind, "inspect", name)
	switch {
	case err != nil:
		return false, errContainer
	case r.exit != 0 && strings.Contains(strings.ToLower(r.stderr), "no such"):
		return false, nil
	case r.exit != 0 || json.Unmarshal([]byte(r.stdout), into) != nil:
		return false, errContainer
	}
	return true, nil
}

func (s *Service) inspectContainer(ctx context.Context, program, name string) (*inspected, error) {
	var all []struct {
		Config struct {
			Image  string
			Labels map[string]string
		}
		State      struct{ Running bool }
		HostConfig struct {
			PortBindings map[string][]struct{ HostPort string }
		}
	}
	found, err := s.inspect(ctx, program, "container", name, &all)
	if err != nil || !found || len(all) == 0 {
		return nil, err
	}
	out := &inspected{labels: all[0].Config.Labels, running: all[0].State.Running, image: all[0].Config.Image}
	for _, bindings := range all[0].HostConfig.PortBindings {
		for _, b := range bindings {
			out.port, _ = strconv.Atoi(b.HostPort)
		}
	}
	return out, nil
}

func (s *Service) inspectVolume(ctx context.Context, program, name string) (*inspected, error) {
	var all []struct{ Labels map[string]string }
	found, err := s.inspect(ctx, program, "volume", name, &all)
	if err != nil || !found || len(all) == 0 {
		return nil, err
	}
	return &inspected{labels: all[0].Labels}, nil
}

// command runs one call that must succeed. Its error says nothing of the output.
func (s *Service) command(ctx context.Context, timeout time.Duration, program string, args ...string) (cmdResult, error) {
	r, err := s.exec(ctx, timeout, program, args...)
	if err != nil || r.exit != 0 {
		return r, errContainer
	}
	return r, nil
}

// exec runs the program. The error is for a program that could not be started or a context
// that ended; a failing program is a result.
func (s *Service) exec(ctx context.Context, timeout time.Duration, program string, args ...string) (cmdResult, error) {
	argv := append([]string{program}, args...)
	if s.local.run != nil {
		return s.local.run(ctx, argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, brand.EnvPrefix) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	stdout, stderr := &limitedBuffer{}, &limitedBuffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = pipeWait
	if err := cmd.Start(); err != nil {
		return cmdResult{exit: -1}, err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait() // the exit code is read from ProcessState
		close(done)
	}()
	timer := s.cfg.Clock.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C():
		_ = cmd.Process.Kill()
		<-done
		return cmdResult{exit: -1}, nil
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-done
		return cmdResult{exit: -1}, ctx.Err()
	}
	return cmdResult{stdout: stdout.b.String(), stderr: stderr.b.String(), exit: cmd.ProcessState.ExitCode()}, nil
}

// limitedBuffer keeps the first maxOutput bytes and drops the rest.
type limitedBuffer struct{ b bytes.Buffer }

func (w *limitedBuffer) Write(p []byte) (int, error) {
	if room := maxOutput - w.b.Len(); room > 0 {
		w.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// quietLogger drops the MySQL driver's messages about a server that is not ready.
type quietLogger struct{}

func (quietLogger) Print(...any) {}

// pingLocal makes one real connection with the password.
func (s *Service) pingLocal(ctx context.Context, c Conn) error {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	if s.local.ping != nil {
		return s.local.ping(ctx, c)
	}
	if c.Engine == engineMySQL {
		cfg := mysql.NewConfig()
		cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
		cfg.User, cfg.Passwd, cfg.DBName = c.Username, c.Password(), c.Database
		cfg.Logger = quietLogger{}
		connector, err := mysql.NewConnector(cfg)
		if err != nil {
			return err
		}
		pool := sql.OpenDB(connector)
		defer pool.Close()
		return pool.PingContext(ctx)
	}
	cfg, err := pgx.ParseConfig("host=" + localHost + " sslmode=disable")
	if err != nil {
		return err
	}
	cfg.Port, cfg.User, cfg.Password, cfg.Database = uint16(c.Port), c.Username, c.Password(), c.Database
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	return conn.Ping(ctx)
}

func localConn(projectID, engine, password string) Conn {
	c := Conn{ProjectID: projectID, Engine: engine, Host: localHost, Database: localUser, Username: localUser, SSLMode: "disable"}
	c.SetPassword(password)
	return c
}

func info(state string, port int) LocalInfo {
	if port == 0 {
		return LocalInfo{State: state}
	}
	return LocalInfo{State: state, Port: &port}
}

func ours(labels map[string]string, projectID, dbID string) bool {
	return labels[labelProduct] == brand.Slug && labels[labelProject] == projectID && labels[labelDatabase] == dbID
}

func labelArgs(projectID, dbID string) []string {
	return []string{
		"--label", labelProduct + "=" + brand.Slug,
		"--label", labelProject + "=" + projectID,
		"--label", labelDatabase + "=" + dbID,
	}
}

func defaultImage(engine string) string {
	if engine == engineMySQL {
		return defaultMySQLImage
	}
	return defaultPostgresImage
}

func innerPort(engine string) int {
	if engine == engineMySQL {
		return 3306
	}
	return 5432
}

// mountPath is where the image keeps its data. The Postgres image moved it in version 18;
// the major version is the number at the start of the tag.
func mountPath(engine, image string) string {
	if engine == engineMySQL {
		return "/var/lib/mysql"
	}
	name, _, _ := strings.Cut(image, "@") // without a digest
	tag := ""
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		tag = name[i+1:]
	}
	digits := len(tag) - len(strings.TrimLeft(tag, "0123456789"))
	if major, err := strconv.Atoi(tag[:digits]); err == nil && major <= 17 {
		return "/var/lib/postgresql/data"
	}
	return "/var/lib/postgresql"
}
