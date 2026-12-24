// Package service keeps the long-running actions of a project alive.
package service

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
)

// errNotBuilt is the answer of everything that has no body.
var errNotBuilt = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This is not available on this server yet."}

// Config is what the service works with.
type Config struct {
	DB        *sql.DB // projects and services
	Clock     clock.Clock
	IDs       *id.Generator
	Logger    *slog.Logger // nil: log nowhere
	Features  *feature.Set
	Terminals *terminal.Manager
	Env       *env.Service // which environment's file is which
	Git       *gitops.Service
	Audit     audit.Recorder
	// Actions resolves what a service runs and decides who may start it.
	Actions  *action.Service
	Notifier rpc.Notifier // service.updated
}

// Service is one long-running action of a project in one folder, and the one that serves
// service.*.
type Service struct {
	ID, ActionID, Workdir string
	State                 string // running, stopped or crashed
	Port                  int    // zero when none is known

	sup *supervisor // set on the value New returns, nil on a listed service
}

// supervisor is what the serving value holds.
type supervisor struct {
	cfg Config
	log *slog.Logger

	// ctx ends the background work, which wg counts.
	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup
	live *sync.Map // the services that are kept running, by id (supervise.go)
}

// New returns the service. It starts nothing.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Clock == nil || cfg.IDs == nil || cfg.Features == nil || cfg.Terminals == nil ||
		cfg.Env == nil || cfg.Git == nil || cfg.Audit == nil || cfg.Actions == nil {
		return nil, errors.New("service: DB, Clock, IDs, Features, Terminals, Env, Git, Audit and Actions are required")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Service{sup: &supervisor{cfg: cfg, log: log, ctx: ctx, stop: stop, live: &sync.Map{}}}, nil
}

// Close ends the background work and waits for it.
func (s *Service) Close() error {
	s.sup.stop()
	s.sup.wg.Wait()
	return nil
}
