// Package db runs the databases of a project: local containers, saved remote connections,
// queries with a write lock, the schema, and export and import.
package db

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/vault"
)

var errUnavailable = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This is not available on this server yet."}

// The engines a connection can have.
const (
	enginePostgres = "postgres"
	engineMySQL    = "mysql"
)

// Conn is what it takes to reach one database. It never prints its password: the field
// holds a function, which fmt and the loggers show only as an address, and which JSON
// leaves out.
type Conn struct {
	ID, ProjectID string
	Engine        string // "postgres" or "mysql"
	Host          string
	Port          int
	Database      string
	Username      string
	SSLMode       string
	password      func() string
}

// SetPassword keeps password for Password.
func (c *Conn) SetPassword(password string) {
	c.password = func() string { return password }
}

// Password returns what SetPassword kept, "" when it was not called.
func (c Conn) Password() string {
	if c.password == nil {
		return ""
	}
	return c.password()
}

// Config is what the service works with. DB, Clock, IDs and Features are required.
type Config struct {
	DB       *sql.DB // db_connections and projects
	Clock    clock.Clock
	IDs      *id.Generator
	Logger   *slog.Logger // nil: log nowhere
	Features *feature.Set
	Vault    *vault.Vault // the database passwords
	Audit    audit.Recorder
	// Project returns the folder of a project's main checkout, where the project file is.
	Project gitops.ProjectLookup
	Jobs    *job.Registry // db.export and db.import
	DataDir string        // short-lived password files are below it
}

// Service serves db.*.
type Service struct {
	cfg     Config
	log     *slog.Logger
	engines map[string]engine
	pools   poolSet
	local   localState
	schema  schemaCache
	dumps   dumpState
	unlocks unlockTable
}

// New returns the service. It starts nothing.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Clock == nil || cfg.IDs == nil || cfg.Features == nil {
		return nil, errors.New("db: DB, Clock, IDs and Features are required")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{
		cfg: cfg, log: log,
		engines: map[string]engine{enginePostgres: postgresEngine{}, engineMySQL: mysqlEngine{}},
		pools:   poolSet{}, local: localState{}, schema: schemaCache{}, dumps: dumpState{}, unlocks: unlockTable{},
	}, nil
}

// Close ends the background work of the service.
func (s *Service) Close() error {
	s.unlocks.close()
	s.dumps.close()
	s.local.close()
	s.schema.close()
	s.pools.close()
	return nil
}

// target is the resolver of connection_id: the project of a saved connection.
func (s *Service) target(ctx context.Context, connectionID string) (rpc.Target, error) {
	var project string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT project_id FROM db_connections WHERE id = ?`, connectionID).Scan(&project)
	return rpc.Target{ProjectID: project}, err
}
