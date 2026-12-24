package daemon

import (
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/agentauth"
	"github.com/shipafk/shipafk/internal/agentconfig"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/worktree"
)

func init() {
	Register(Module{Name: "agent-config", Order: OrderAgentConfig, Init: initAgentConfig})
}

// initAgentConfig builds the agent configuration service, registers agent.config.* behind
// the agent-config switch and provides the service.
func initAgentConfig(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	features, ok3 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the agent configuration module needs the services of the core module")
	}
	recorder, ok1 := Lookup[audit.Recorder](d)
	auth, ok2 := Lookup[*agentauth.Service](d)
	repos, ok3 := Lookup[*gitops.Service](d)
	trees, ok4 := Lookup[*worktree.Service](d)
	landings, ok5 := Lookup[*landing.Service](d)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return errors.New("daemon: the agent configuration module needs the audit, agent, gitops, session and landing modules")
	}
	svc := agentconfig.New(agentconfig.Config{
		Env: auth, Trees: trees, Landings: landings, Git: repos, Project: projectDir(db),
		Audit: recorder, DB: db, DataDir: d.Layout.Data, Features: features, Logger: d.Log,
	})
	svc.Register(router)
	return Provide(d, svc)
}
