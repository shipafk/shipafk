// Package preview lists the local ports a project's processes listen on and carries TCP
// connections to them over tunnel channels.
package preview

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/service"
	"github.com/shipafk/shipafk/internal/terminal"
)

var (
	errUnavailable = &rpc.Error{Code: -32000, DataCode: "unavailable", Message: "This is not available on this server yet."}
	errParams      = &rpc.Error{Code: -32000, DataCode: "invalid_argument", Message: "The parameters are not valid for this method."}
)

// Config is what the service works with. DB, Clock, IDs and Features are required.
type Config struct {
	DB       *sql.DB // projects, sessions, terminals, services and action_runs
	Clock    clock.Clock
	IDs      *id.Generator // tunnel ids
	Logger   *slog.Logger  // nil: log nowhere
	Features *feature.Set
	// Project returns the folder of a project's main checkout.
	Project   gitops.ProjectLookup
	Terminals *terminal.Manager
	Actions   *action.Service
	Services  *service.Service
	// Grant announces a channel kind and ref on the caller's connection.
	Grant func(ctx context.Context, kind, ref string) error
}

// Service serves preview.* and the tunnel channel.
type Service struct {
	cfg     Config
	log     *slog.Logger
	ports   portCache
	tunnels tunnelTable
}

// New returns the service. It starts nothing.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Clock == nil || cfg.IDs == nil || cfg.Features == nil {
		return nil, errors.New("preview: DB, Clock, IDs and Features are required")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{cfg: cfg, log: log, ports: portCache{}, tunnels: tunnelTable{}}, nil
}

// Close ends every tunnel.
func (s *Service) Close() error {
	s.tunnels.close()
	s.ports.close()
	return nil
}

// Register registers the preview.* methods on r, each behind the preview switch. The
// project_id resolver is the one the terminal module sets.
func (s *Service) Register(r *rpc.Router) {
	handle := func(name string, h rpc.Handler) {
		r.Register(name, s.cfg.Features.Wrap(feature.Preview, h))
	}
	handle("preview.ports", s.handlePorts)
	handle("preview.dial", s.handleDial)
}

// handlePorts serves preview.ports.
func (s *Service) handlePorts(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
	}
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	ports, err := s.Ports(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	if ports == nil {
		ports = []Port{}
	}
	return struct {
		Ports []Port `json:"ports"`
	}{ports}, nil
}

// handleDial serves preview.dial: the id of a tunnel that the caller's connection may open.
func (s *Service) handleDial(ctx context.Context, req *rpc.Request) (any, error) {
	var p struct {
		ProjectID string `json:"project_id"`
		Port      int    `json:"port"`
	}
	if json.Unmarshal(req.Params, &p) != nil {
		return nil, errParams
	}
	tunnel, err := s.Dial(ctx, p.ProjectID, p.Port)
	if err != nil {
		return nil, err
	}
	return struct {
		Tunnel string `json:"tunnel"`
	}{tunnel}, nil
}
