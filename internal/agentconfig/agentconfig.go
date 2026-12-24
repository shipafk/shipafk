// Package agentconfig serves a member's and a project's agent configuration (F-21): the
// agent.config.* methods. It works with ids and kinds; where a file lives is the agent
// adapter's knowledge.
package agentconfig

import (
	"context"
	"database/sql"
	"fmt"
	iofs "io/fs"
	"log/slog"
	"regexp"
	"strings"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/worktree"
)

// serverError is the JSON-RPC code of a refused call.
const serverError = -32000

var (
	errInvalidID = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "This is not a configuration file."}
	errNotBuilt  = &rpc.Error{Code: serverError, DataCode: "unavailable", Message: "This is not available on this server yet."}
)

// Kind is what a configuration file is.
type Kind string

// The kinds of configuration files. A rule, skill, command and agent have a name; the
// others exist once in each scope.
const (
	KindInstructions Kind = "instructions"
	KindRule         Kind = "rule"
	KindSkill        Kind = "skill"
	KindCommand      Kind = "command"
	KindAgent        Kind = "agent"
	KindSettings     Kind = "settings"
	KindMCP          Kind = "mcp"
	KindManaged      Kind = "managed"
)

// ID names one configuration file of a scope.
type ID struct {
	Kind Kind
	Name string // empty for a kind that exists once
}

// String is the id as the protocol writes it.
func (i ID) String() string {
	if i.Name == "" {
		return string(i.Kind)
	}
	return string(i.Kind) + ":" + i.Name
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ParseID reads an id of the protocol: "instructions", "settings", "mcp", "managed", or
// "rule:", "skill:", "command:" or "agent:" followed by a name. It is the only reader of ids, so a
// name it returns is safe to use as one path element.
func ParseID(s string) (ID, error) {
	kind, name, named := strings.Cut(s, ":")
	switch k := Kind(kind); k {
	case KindInstructions, KindSettings, KindMCP, KindManaged:
		if !named {
			return ID{Kind: k}, nil
		}
	case KindRule, KindSkill, KindCommand, KindAgent:
		if named && namePattern.MatchString(name) {
			return ID{Kind: k, Name: name}, nil
		}
	}
	return ID{}, errInvalidID
}

// Etag is the version tag of a file on disk, in the form fs.read and fs.write use.
func Etag(fi iofs.FileInfo) string {
	return fmt.Sprintf("m%d-%d", fi.ModTime().UnixMilli(), fi.Size())
}

// Target says whose configuration a call is about.
type Target struct {
	MemberID  string // the caller
	Agent     agent.AgentAdapter
	ProjectID string // empty in the global scope
}

// File is one entry of agent.config.list.
type File struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
}

// Written is the answer of agent.config.write.
type Written struct {
	Etag      string  `json:"etag"`
	LandingID *string `json:"landing_id"` // nil when the file did not go through landing
}

// store holds the files of one scope.
type store interface {
	list(ctx context.Context, t Target) ([]File, error)
	read(ctx context.Context, t Target, file ID) (content, etag string, err error)
	// write replaces the file. A non-nil ifMatch that differs from the etag read would
	// return now is a conflict, and nothing is written.
	write(ctx context.Context, t Target, file ID, content string, ifMatch *string) (Written, error)
	// remove deletes the file and returns the landing's id, or nil without a landing.
	remove(ctx context.Context, t Target, file ID) (landingID *string, err error)
}

// MemberEnv gives the environment of a member's processes: *agentauth.Service implements it.
type MemberEnv interface {
	MemberEnv(ctx context.Context, memberID string) (agent.Env, error)
}

// Config is what a Service is built from.
type Config struct {
	Agents   func(id string) (agent.AgentAdapter, bool) // nil: agent.Lookup
	Env      MemberEnv
	Trees    *worktree.Service
	Landings *landing.Service
	Git      *gitops.Service
	Project  gitops.ProjectLookup // the folder of a project's main checkout
	Audit    audit.Recorder
	DB       *sql.DB
	DataDir  string
	Clock    clock.Clock   // nil: the real clock
	IDs      *id.Generator // nil: a generator on Clock
	Features *feature.Set  // nil: every switch is off
	Logger   *slog.Logger  // nil: logs nowhere
}

// Service serves agent.config.*.
type Service struct {
	cfg             Config
	global, project store
}

// New returns a Service. It starts nothing.
func New(cfg Config) *Service {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Features == nil {
		cfg.Features = feature.New(nil, cfg.Logger)
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real{}
	}
	if cfg.IDs == nil {
		cfg.IDs = id.NewGenerator(cfg.Clock.Now)
	}
	if cfg.Agents == nil {
		cfg.Agents = agent.Lookup
	}
	s := &Service{cfg: cfg}
	s.global = newGlobalStore(&s.cfg)
	s.project = newProjectStore(&s.cfg)
	return s
}
