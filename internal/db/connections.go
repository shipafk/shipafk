// Saved remote connections: their checks, their rows and their passwords in the vault.

package db

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/vault"
)

// The kinds a connection can have.
const (
	kindLocal  = "local"
	kindRemote = "remote"
)

// The SSL modes a connection can have. require encrypts without checking the certificate,
// verify-full checks it against the system's certificates.
const (
	sslDisable    = "disable"
	sslRequire    = "require"
	sslVerifyFull = "verify-full"
)

const (
	// connectTimeout is below the 10 seconds a test may take, so the answer is out in time.
	connectTimeout = 9 * time.Second
	lookupTimeout  = 5 * time.Second

	maxConnectionName = 64
	maxHost           = 253
	maxIdentifier     = 128 // database and user
	maxDriverText     = 1000

	loopback = "127.0.0.1" // where a local database listens
)

func connectionError(code, message string) *rpc.Error {
	return &rpc.Error{Code: -32000, DataCode: code, Message: message}
}

var (
	errConnectionParams = connectionError("invalid_argument", "The parameters are not valid for this method.")
	errConnectionName   = connectionError("invalid_argument", "A name has 1 to 64 characters.")
	errConnectionTaken  = connectionError("conflict", "This project already has a connection with this name.")
	errConnectionHost   = connectionError("invalid_argument", "Give the host as a name or an address, without a scheme, port or path.")
	errConnectionPort   = connectionError("invalid_argument", "A port is a number from 1 to 65535.")
	errConnectionDB     = connectionError("invalid_argument", "A database name has 1 to 128 characters.")
	errConnectionUser   = connectionError("invalid_argument", "A user name has 1 to 128 characters.")
	errConnectionSSL    = connectionError("invalid_argument", "The SSL mode is disable, require or verify-full.")
	errConnectionPublic = connectionError("invalid_argument", "SSL can only be disabled for a private address.")
	errPasswordAgain    = connectionError("invalid_argument", "Enter the password again to change the host or the port.")
	errNoConnection     = connectionError("not_found", "This connection does not exist.")
	errFromProjectFile  = connectionError("failed_precondition", "This database comes from the project file. Change it there.")
	errConnectionMoved  = connectionError("conflict", "The connection was changed by someone else. Load it again.")
	errNotRunning       = connectionError("failed_precondition", "This database is not running.")

	errPrivateOnly = errors.New("SSL is disabled and the host does not have a private address")
)

// Connection is a connection as db.connections.* returns it. It has no field for the
// password or anything made from it.
type Connection struct {
	ID            string  `json:"id"`
	ProjectID     string  `json:"project_id"`
	Name          string  `json:"name"`
	Engine        string  `json:"engine"`
	Kind          string  `json:"kind"`
	Host          *string `json:"host"`
	Port          *int    `json:"port"`
	Database      *string `json:"database"`
	Username      *string `json:"username"`
	SSLMode       *string `json:"ssl_mode"`
	ReadOnly      bool    `json:"read_only"`
	Image         *string `json:"image"`
	CreatedAt     int64   `json:"created_at"`
	UnlockedUntil *int64  `json:"unlocked_until"`
}

type connectionAnswer struct {
	Connection Connection `json:"connection"`
}

type connectionsAnswer struct {
	Connections []Connection `json:"connections"`
}

// connectionRow is a row of db_connections.
type connectionRow struct {
	Connection
	secretID *string
}

const selectConnection = `SELECT id, project_id, name, engine, kind, host, port, database, username,
	secret_id, ssl_mode, read_only, image, created_at FROM db_connections`

func scanConnection(scan func(...any) error) (connectionRow, error) {
	var r connectionRow
	err := scan(&r.ID, &r.ProjectID, &r.Name, &r.Engine, &r.Kind, &r.Host, &r.Port, &r.Database, &r.Username,
		&r.secretID, &r.SSLMode, &r.ReadOnly, &r.Image, &r.CreatedAt)
	return r, err
}

func (s *Service) connectionByID(ctx context.Context, connectionID string) (connectionRow, error) {
	r, err := scanConnection(s.cfg.DB.QueryRowContext(ctx, selectConnection+` WHERE id = ?`, connectionID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return connectionRow{}, errNoConnection
	}
	if err != nil {
		return connectionRow{}, fmt.Errorf("db: read connection: %w", err)
	}
	return r, nil
}

func decodeParams(req *rpc.Request, into any) error {
	if json.Unmarshal(req.Params, into) != nil {
		return errConnectionParams
	}
	return nil
}

// listConnections serves db.connections.list.
func (s *Service) listConnections(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	rows, err := s.cfg.DB.QueryContext(ctx, selectConnection+` WHERE project_id = ? ORDER BY name, id`, p.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("db: list connections: %w", err)
	}
	defer rows.Close()
	out := connectionsAnswer{Connections: []Connection{}}
	for rows.Next() {
		r, err := scanConnection(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("db: list connections: %w", err)
		}
		out.Connections = append(out.Connections, r.Connection)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: list connections: %w", err)
	}
	return out, nil
}

// createConnection serves db.connections.create.
func (s *Service) createConnection(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
		Name      string `json:"name"`
		Engine    string `json:"engine"`
		Kind      string `json:"kind"`
		Host      string `json:"host"`
		Port      int    `json:"port"`
		Database  string `json:"database"`
		Username  string `json:"username"`
		Password  string `json:"password"`
		SSLMode   string `json:"ssl_mode"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	if p.Kind != kindRemote || (p.Engine != enginePostgres && p.Engine != engineMySQL) {
		return nil, errConnectionParams
	}
	if p.SSLMode == "" {
		p.SSLMode = sslRequire
	}
	if err := checkConnection(p.Name, p.Host, p.Port, p.Database, p.Username, p.SSLMode); err != nil {
		return nil, err
	}
	if p.SSLMode == sslDisable {
		if err := checkPrivateHost(ctx, p.Host); err != nil {
			return nil, err
		}
	}
	connectionID := s.cfg.IDs.ULID()
	if err := s.checkNameFree(ctx, p.ProjectID, p.Name, connectionID); err != nil {
		return nil, err
	}

	secretID, key, err := s.storePassword(ctx, p.ProjectID, connectionID, p.Password)
	if err != nil {
		return nil, err
	}
	createdAt := s.cfg.Clock.Now().UnixMilli()
	_, err = s.cfg.DB.ExecContext(ctx, `INSERT INTO db_connections
		(id, project_id, name, engine, kind, host, port, database, username, secret_id, ssl_mode, read_only, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		connectionID, p.ProjectID, p.Name, p.Engine, kindRemote, p.Host, p.Port, p.Database, p.Username,
		secretID, p.SSLMode, createdAt)
	if err != nil {
		s.dropPassword(ctx, p.ProjectID, key)
		if taken := s.checkNameFree(ctx, p.ProjectID, p.Name, connectionID); taken != nil {
			return nil, taken
		}
		return nil, fmt.Errorf("db: save connection: %w", err)
	}
	r, err := s.connectionByID(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	return connectionAnswer{r.Connection}, nil
}

// updateConnection serves db.connections.update. What the params leave out stays. A new
// host or port needs the password, so a saved password is never sent to another server.
func (s *Service) updateConnection(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ConnectionID string  `json:"connection_id"`
		Name         *string `json:"name"`
		Host         *string `json:"host"`
		Port         *int    `json:"port"`
		Database     *string `json:"database"`
		Username     *string `json:"username"`
		Password     *string `json:"password"`
		SSLMode      *string `json:"ssl_mode"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	old, err := s.connectionByID(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}
	if old.Kind != kindRemote {
		return nil, errFromProjectFile
	}

	name := valueOr(p.Name, old.Name)
	host := valueOr(p.Host, valueOr(old.Host, ""))
	port := valueOr(p.Port, valueOr(old.Port, 0))
	database := valueOr(p.Database, valueOr(old.Database, ""))
	username := valueOr(p.Username, valueOr(old.Username, ""))
	mode := valueOr(p.SSLMode, valueOr(old.SSLMode, sslRequire))
	if mode == "" {
		mode = sslRequire
	}
	moved := host != valueOr(old.Host, "") || port != valueOr(old.Port, 0)
	if moved && p.Password == nil {
		return nil, errPasswordAgain
	}
	if err := checkConnection(name, host, port, database, username, mode); err != nil {
		return nil, err
	}
	if mode == sslDisable && (moved || mode != valueOr(old.SSLMode, "")) {
		if err := checkPrivateHost(ctx, host); err != nil {
			return nil, err
		}
	}
	if err := s.checkNameFree(ctx, old.ProjectID, name, old.ID); err != nil {
		return nil, err
	}

	// A new password goes under a new id, and one statement moves the row to it together
	// with the host and the port. No reader sees a new address with the old password.
	secretID, newKey := old.secretID, ""
	if p.Password != nil {
		stored, key, err := s.storePassword(ctx, old.ProjectID, old.ID, *p.Password)
		if err != nil {
			return nil, err
		}
		secretID, newKey = &stored, key
	}
	oldKey, err := s.passwordKey(ctx, old.secretID)
	if err != nil {
		s.dropPassword(ctx, old.ProjectID, newKey)
		return nil, err
	}
	// The conditions refuse the change when someone moved the connection in the meantime.
	res, err := s.cfg.DB.ExecContext(ctx, `UPDATE db_connections
		SET name = ?, host = ?, port = ?, database = ?, username = ?, secret_id = ?, ssl_mode = ?
		WHERE id = ? AND host IS ? AND port IS ? AND secret_id IS ?`,
		name, host, port, database, username, secretID, mode,
		old.ID, old.Host, old.Port, old.secretID)
	if err != nil {
		s.dropPassword(ctx, old.ProjectID, newKey)
		if taken := s.checkNameFree(ctx, old.ProjectID, name, old.ID); taken != nil {
			return nil, taken
		}
		return nil, fmt.Errorf("db: change connection: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		s.dropPassword(ctx, old.ProjectID, newKey)
		return nil, errConnectionMoved
	}
	if newKey != "" {
		s.dropPassword(ctx, old.ProjectID, oldKey)
	}
	r, err := s.connectionByID(ctx, old.ID)
	if err != nil {
		return nil, err
	}
	return connectionAnswer{r.Connection}, nil
}

// deleteConnection serves db.connections.delete: the row and its password go.
func (s *Service) deleteConnection(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ConnectionID string `json:"connection_id"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	old, err := s.connectionByID(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}
	if old.Kind != kindRemote {
		return nil, errFromProjectFile
	}
	key, err := s.passwordKey(ctx, old.secretID)
	if err != nil {
		return nil, err
	}
	// The row refers to the secret, so it goes first.
	if _, err := s.cfg.DB.ExecContext(ctx, `DELETE FROM db_connections WHERE id = ?`, old.ID); err != nil {
		return nil, fmt.Errorf("db: delete connection: %w", err)
	}
	if key != "" {
		if err := s.cfg.Vault.Delete(context.WithoutCancel(ctx), vault.Scope("project"), old.ProjectID, key); err != nil {
			return nil, err
		}
	}
	return connectionAnswer{old.Connection}, nil
}

// testConnection serves db.connections.test: it connects and closes again. A failure is the
// driver's text without the password and the connection string.
func (s *Service) testConnection(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ConnectionID string `json:"connection_id"`
	}
	if err := decodeParams(req, &p); err != nil {
		return nil, err
	}
	ctx, stop := context.WithTimeout(ctx, connectTimeout)
	defer stop()
	r, err := s.connectionByID(ctx, p.ConnectionID)
	if err != nil {
		return nil, err
	}
	c, err := s.conn(ctx, r)
	if err != nil {
		return nil, err
	}
	if err := connectOnce(ctx, c); err != nil {
		return nil, connectionError("failed_precondition", cleanDriverText(err, c.Password()))
	}
	return connectionAnswer{r.Connection}, nil
}

// conn is what it takes to reach the database of a row, the password included. A local
// database listens on the loopback address without SSL.
func (s *Service) conn(ctx context.Context, r connectionRow) (Conn, error) {
	c := Conn{
		ID: r.ID, ProjectID: r.ProjectID, Engine: r.Engine,
		Host: valueOr(r.Host, ""), Port: valueOr(r.Port, 0),
		Database: valueOr(r.Database, ""), Username: valueOr(r.Username, ""),
		SSLMode: valueOr(r.SSLMode, sslRequire),
	}
	if r.Kind == kindLocal {
		if c.Host == "" {
			c.Host = loopback
		}
		c.SSLMode = valueOr(r.SSLMode, sslDisable)
		if c.Port == 0 {
			return Conn{}, errNotRunning
		}
	}
	if r.secretID != nil {
		password, err := s.cfg.Vault.Get(ctx, *r.secretID)
		if err != nil {
			return Conn{}, err
		}
		c.SetPassword(password)
	}
	return c, nil
}

// storePassword puts password in the vault under a key of its own and returns the id of the
// secret and that key.
func (s *Service) storePassword(ctx context.Context, projectID, connectionID, password string) (secretID, key string, err error) {
	key = "db:" + connectionID + ":" + s.cfg.IDs.ULID()
	secretID, err = s.cfg.Vault.Put(ctx, vault.Scope("project"), projectID, key, password)
	if err != nil {
		return "", "", err
	}
	return secretID, key, nil
}

// passwordKey is the vault key of the secret, "" when there is none.
func (s *Service) passwordKey(ctx context.Context, secretID *string) (string, error) {
	if secretID == nil {
		return "", nil
	}
	var key string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT key FROM secrets WHERE id = ?`, *secretID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("db: read secret: %w", err)
	}
	return key, nil
}

// dropPassword removes a secret that no row refers to. A failure leaves an unused encrypted
// value behind, which is logged and does not fail the call.
func (s *Service) dropPassword(ctx context.Context, projectID, key string) {
	if key == "" {
		return
	}
	if err := s.cfg.Vault.Delete(context.WithoutCancel(ctx), vault.Scope("project"), projectID, key); err != nil {
		s.log.Warn("db: an unused secret could not be removed", "project_id", projectID)
	}
}

// checkNameFree refuses a name that another connection of the project has.
func (s *Service) checkNameFree(ctx context.Context, projectID, name, connectionID string) error {
	var n int
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM db_connections WHERE project_id = ? AND name = ? AND id != ?`,
		projectID, name, connectionID).Scan(&n)
	if err != nil {
		return fmt.Errorf("db: check the name: %w", err)
	}
	if n != 0 {
		return errConnectionTaken
	}
	return nil
}

func valueOr[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}
	return *p
}

func checkConnection(name, host string, port int, database, username, mode string) error {
	switch {
	case !plainText(name, maxConnectionName):
		return errConnectionName
	case !validHost(host):
		return errConnectionHost
	case port < 1 || port > 65535:
		return errConnectionPort
	case !plainText(database, maxIdentifier):
		return errConnectionDB
	case !plainText(username, maxIdentifier):
		return errConnectionUser
	case !slices.Contains([]string{sslDisable, sslRequire, sslVerifyFull}, mode):
		return errConnectionSSL
	}
	return nil
}

// plainText is 1 to max characters of valid text without control characters.
func plainText(v string, max int) bool {
	n := utf8.RuneCountInString(v)
	return n >= 1 && n <= max && utf8.ValidString(v) && !strings.ContainsFunc(v, unicode.IsControl)
}

// validHost is a host name or an IP address alone: no scheme, user, port, path or list. A
// path would make the Postgres driver open a local socket.
func validHost(host string) bool {
	if !plainText(host, maxHost) || strings.ContainsFunc(host, unicode.IsSpace) || strings.ContainsAny(host, `/\@?#,%[]=`) {
		return false
	}
	if strings.Contains(host, ":") {
		_, err := netip.ParseAddr(host) // an IPv6 address; anything else has a port
		return err == nil
	}
	return true
}

// privateAddress is a loopback address or one of the private ranges.
func privateAddress(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate()
}

// checkPrivateHost refuses a host unless every address it has is private.
func checkPrivateHost(ctx context.Context, host string) error {
	if a, err := netip.ParseAddr(host); err == nil {
		if !privateAddress(a) {
			return errConnectionPublic
		}
		return nil
	}
	ctx, stop := context.WithTimeout(ctx, lookupTimeout)
	defer stop()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addrs) == 0 || slices.ContainsFunc(addrs, func(a netip.Addr) bool { return !privateAddress(a) }) {
		return errConnectionPublic
	}
	return nil
}

// dialerFor is the dialer of a connection. With SSL disabled it checks the address it is
// about to connect to, because a name can point somewhere else than when it was saved.
func dialerFor(mode string) *net.Dialer {
	d := &net.Dialer{}
	if mode != sslDisable {
		return d
	}
	d.Control = func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !privateAddress(ap.Addr()) {
			return errPrivateOnly
		}
		return nil
	}
	return d
}

// tlsFor is the TLS setting of an SSL mode, nil for disable. A nil RootCAs means the
// system's certificates.
func tlsFor(mode, host string) *tls.Config {
	switch mode {
	case sslDisable:
		return nil
	case sslVerifyFull:
		return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	default:
		// require asks for encryption only, as it does in the database's own clients.
		return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}
	}
}

// connectOnce signs in to the database and closes the connection again.
func connectOnce(ctx context.Context, c Conn) error {
	switch c.Engine {
	case enginePostgres:
		return connectPostgres(ctx, c)
	case engineMySQL:
		return connectMySQL(ctx, c)
	}
	return errors.New("unknown database engine")
}

func connectPostgres(ctx context.Context, c Conn) error {
	// The string only makes a config; everything that names the server or the account is
	// set on the config, so no password is ever part of a connection string.
	cfg, err := pgconn.ParseConfig("host=localhost port=5432 user=unset dbname=unset sslmode=disable sslnegotiation=postgres")
	if err != nil {
		return err
	}
	cfg.Host, cfg.Port = c.Host, uint16(c.Port) // the port was checked when it was saved
	cfg.Database, cfg.User, cfg.Password = c.Database, c.Username, c.Password()
	cfg.TLSConfig = tlsFor(c.SSLMode, c.Host)
	cfg.Fallbacks = nil // never a second try with less protection
	cfg.RuntimeParams = map[string]string{}
	cfg.ValidateConnect = nil
	cfg.ConnectTimeout = 0 // ctx has the deadline
	cfg.DialFunc = dialerFor(c.SSLMode).DialContext
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	_ = conn.Close(ctx) // the sign-in worked, which is what was asked
	return nil
}

// quietLog keeps the MySQL driver from writing to the server's standard error.
type quietLog struct{}

func (quietLog) Print(...any) {}

func connectMySQL(ctx context.Context, c Conn) error {
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	cfg.DBName, cfg.User, cfg.Passwd = c.Database, c.Username, c.Password()
	cfg.TLS = tlsFor(c.SSLMode, c.Host)
	cfg.DialFunc = dialerFor(c.SSLMode).DialContext
	cfg.Logger = quietLog{}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return err
	}
	conn, err := connector.Connect(ctx)
	if err != nil {
		return err
	}
	_ = conn.Close() // the sign-in worked, which is what was asked
	return nil
}

var connectionStrings = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|mysql)://\S*`),
	regexp.MustCompile(`\S*@(?:tcp|unix)\([^)]*\)\S*`),
	regexp.MustCompile("(?i)`?\\b(?:host|hostaddr|port|user|dbname|database|password|sslmode)=[^\\s`]*`?"),
}

// cleanDriverText is the text of a driver's error without the password and without
// connection strings, on one line and of a bounded length.
func cleanDriverText(err error, password string) string {
	// The Postgres driver starts its message with the user and the database.
	var connect *pgconn.ConnectError
	if errors.As(err, &connect) && connect.Unwrap() != nil {
		err = connect.Unwrap()
	}
	text := err.Error()
	if password != "" {
		for _, form := range []string{url.QueryEscape(password), url.PathEscape(password), password} {
			text = strings.ReplaceAll(text, form, "[removed]")
		}
	}
	for _, re := range connectionStrings {
		text = re.ReplaceAllString(text, "[removed]")
	}
	text = strings.Join(strings.FieldsFunc(strings.ToValidUTF8(text, ""), func(r rune) bool {
		return r == '\n' || r == '\r' || r == '\t' || unicode.IsControl(r)
	}), " ")
	if runes := []rune(text); len(runes) > maxDriverText {
		text = string(runes[:maxDriverText])
	}
	return text
}
