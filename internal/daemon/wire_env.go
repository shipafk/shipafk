package daemon

import (
	"context"
	"database/sql"
	"errors"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/vault"
	"github.com/shipafk/shipafk/internal/worktree"
)

func init() {
	Register(Module{Name: "env", Order: OrderEnv, Init: initEnv})
	// The masker belongs to the session module, which starts after env.
	Register(Module{Name: "env-redact", Order: OrderAction, Init: initEnvRedact})
}

// initEnv builds the env service, registers the env methods behind the env switch and
// provides the service.
func initEnv(d *Deps) error {
	router, ok1 := Lookup[*rpc.Router](d)
	db, ok2 := Lookup[*sql.DB](d)
	features, ok3 := Lookup[*feature.Set](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the env module needs the services of the core module")
	}
	secrets, ok1 := Lookup[*vault.Vault](d)
	recorder, ok2 := Lookup[audit.Recorder](d)
	repos, ok3 := Lookup[*gitops.Service](d)
	if !ok1 || !ok2 || !ok3 {
		return errors.New("daemon: the env module needs the vault, audit and gitops modules")
	}
	clk := clock.Real{}
	svc, err := env.New(env.Config{
		DB: db, Clock: clk, IDs: id.NewGenerator(clk.Now), Logger: d.Log, Features: features,
		Vault: secrets, Audit: recorder, Git: repos, Project: projectDir(db),
		Worktrees: func() *worktree.Service {
			trees, _ := Lookup[*worktree.Service](d)
			return trees
		},
	})
	if err != nil {
		return err
	}
	// The masker starts later, so it is looked up after each change.
	svc.Register(router, func() { maskEnv(d) })
	return Provide(d, svc)
}

// initEnvRedact makes the env values of a project a source of the masker.
func initEnvRedact(d *Deps) error {
	_, ok1 := Lookup[*feature.Set](d)
	_, ok2 := Lookup[*redact.Masker](d)
	if !ok1 || !ok2 {
		return errors.New("daemon: the env masker needs the core and session modules")
	}
	maskEnv(d)
	return nil
}

// maskEnv sets the env source of the masker, only with the env switch on. Setting it again
// makes the masker drop what the source said before and ask it anew. The env service is
// looked up at each call.
func maskEnv(d *Deps) {
	features, ok1 := Lookup[*feature.Set](d)
	masker, ok2 := Lookup[*redact.Masker](d)
	if !ok1 || !ok2 || !features.On(feature.Env) {
		return
	}
	masker.SetSource("env", func(ctx context.Context, projectID, _ string) []string {
		svc, ok := Lookup[*env.Service](d)
		if !ok {
			return nil
		}
		return svc.Secrets(ctx, projectID)
	})
}
