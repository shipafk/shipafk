// Package action lists the actions of a project, decides who may run each and runs them.
package action

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
)

// errNotBuilt is the answer of everything that has no body.
var errNotBuilt = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This is not available on this server yet."}

// errProofRequired is the router's answer for a failed proof step (PROTOCOL 6.3 item 5).
var errProofRequired = &rpc.Error{Code: -32000, DataCode: "proof_required", Message: "This needs a fresh confirmation from your device."}

// Pusher sends the push of a finished run.
type Pusher interface {
	Notify(ctx context.Context, deviceIDs []string, category string, c push.Content) error
}

// Config is what the service works with.
type Config struct {
	DB        *sql.DB // projects, action_runs and the member's devices
	Clock     clock.Clock
	IDs       *id.Generator
	Logger    *slog.Logger // nil: log nowhere
	Features  *feature.Set
	Terminals *terminal.Manager
	Env       *env.Service // which environment's file is which
	Git       *gitops.Service
	Audit     audit.Recorder
	// Project returns the folder of a project's main checkout, where the project file is.
	Project gitops.ProjectLookup
	// Manifests returns the integrations, whose actions join the catalogue.
	Manifests func() []integration.Manifest
	// Proofs returns the checker of device proofs, nil when there is none. It is asked at
	// each request.
	Proofs   func() rpc.ProofChecker
	Notifier rpc.Notifier // action.finished
	Push     Pusher
	Masker   *redact.Masker // of the run logs
	// Grant announces a channel kind and ref on the caller's connection.
	Grant   func(ctx context.Context, kind, ref string) error
	DataDir string // the run logs are below it
}

// Service serves action.*.
type Service struct {
	cfg Config
	log *slog.Logger

	// ctx ends the background work of the runs, which wg counts.
	ctx  context.Context
	stop context.CancelFunc
	wg   *sync.WaitGroup
	runs *sync.Map // the runs that are going on, by run id (run.go)
}

// New returns the service. It starts nothing.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Clock == nil || cfg.IDs == nil || cfg.Features == nil || cfg.Terminals == nil ||
		cfg.Env == nil || cfg.Git == nil || cfg.Audit == nil || cfg.Project == nil {
		return nil, errors.New("action: DB, Clock, IDs, Features, Terminals, Env, Git, Audit and Project are required")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Service{cfg: cfg, log: log, ctx: ctx, stop: stop, wg: &sync.WaitGroup{}, runs: &sync.Map{}}, nil
}

// Close ends the background work and waits for it.
func (s *Service) Close() error {
	s.stop()
	s.wg.Wait()
	return nil
}

// CheckProtected decides whether req may run r: first the role of the caller, then, for a
// protected action, the device proof of the request. It refuses when the proof cannot be
// checked. A proof is used up by the check, so it is called at most once for a request, with
// the request as it was received.
func (s *Service) CheckProtected(ctx context.Context, req *rpc.Request, r Resolved) error {
	if err := Protected(r, req.Principal.Role()); err != nil {
		return err
	}
	if !r.Protected {
		return nil
	}
	if s.cfg.Proofs == nil || req.Proof == nil {
		return errProofRequired
	}
	checker := s.cfg.Proofs()
	if checker == nil || checker.CheckProof(ctx, req) != nil {
		return errProofRequired
	}
	return nil
}
