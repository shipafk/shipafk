package project_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/project"
)

// dataEnv is the projects service wired as the daemon wires it: the data directory comes
// in through EnableClone (CloneConfig.DataDir, wire_project.go passes the layout's data dir).
func dataEnv(t *testing.T, dataDir string) *env {
	t.Helper()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: &notes{}, IDs: e.ids})
	t.Cleanup(func() { cancel(); jobs.Wait() })
	err := e.svc.EnableClone(e.router, project.CloneConfig{
		Jobs: jobs, State: integration.NewStore(e.db, e.clk), DataDir: dataDir,
		Manifests: func() []integration.Manifest { return nil },
	})
	if err != nil {
		t.Fatalf("EnableClone: %v", err)
	}
	return e
}

// D-59: adopt refuses (invalid_argument with a reason) a git top folder that is the data
// directory, inside it or a parent of it, compared on canonical paths; nothing is recorded.
// A sibling repository of the data directory is still adopted.
func TestF10_D59_adoptRefusesDataDirInsideAndParent(t *testing.T) {
	raw := t.TempDir() // on macOS a /var path whose canonical form is /private/var
	wrap := filepath.Join(raw, "wrap")
	data := filepath.Join(wrap, "state", "data")
	mustMkdir(t, data)
	makeRepo(t, wrap)                                  // parent of the data directory
	makeRepo(t, data)                                  // the data directory itself
	makeRepo(t, filepath.Join(data, "worktrees", "r")) // inside it
	sib := filepath.Join(raw, "sibling")
	mustMkdir(t, sib)
	makeRepo(t, sib)

	for _, dataDir := range []string{data, canon(t, data)} {
		e := dataEnv(t, dataDir)
		for _, p := range []string{
			wrap, canon(t, wrap), data, canon(t, data),
			filepath.Join(data, "worktrees", "r"), canon(t, filepath.Join(data, "worktrees", "r")),
			filepath.Join(data, "worktrees", "r", "..", "r"),
		} {
			before := e.rowCount()
			a := e.fail("owner", "project.create", map[string]any{"source": "adopt", "path": p}, "invalid_argument")
			if a.Message == "" {
				t.Errorf("adopt refusal without a reason")
			}
			if e.rowCount() != before {
				t.Errorf("a refused adopt recorded a project")
			}
		}
		e.adopt("owner", sib)
	}
}
