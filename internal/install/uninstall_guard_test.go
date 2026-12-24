package install_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/install"
)

// assertUninstallRefused checks that a failed uninstall changed nothing: the service is
// still registered, both binaries and the whole data directory are byte-identical.
func assertUninstallRefused(t *testing.T, r *rig, err error, binBefore [2]string, dataBefore map[string]entry) {
	t.Helper()
	if err == nil {
		t.Fatalf("uninstall succeeded, want it refused")
	}
	if st, serr := r.svc.Status(r.serviceName()); serr != nil || !st.Installed {
		t.Errorf("service after a refused uninstall = %+v, %v; want it still installed", st, serr)
	}
	for i, p := range []string{r.cliPath, r.daemonPath} {
		if !exists(p) || readFile(t, p) != binBefore[i] {
			t.Errorf("binary %s changed or vanished after a refused uninstall", p)
		}
	}
	if after := snapshot(t, r.layout.Data); !equalSnap(dataBefore, after) {
		t.Errorf("data directory changed by a refused uninstall: before %v, after %v", names(dataBefore), names(after))
	}
}

func binBodies(t *testing.T, r *rig) [2]string {
	t.Helper()
	return [2]string{readFile(t, r.cliPath), readFile(t, r.daemonPath)}
}

func TestF05_edge_uninstallRefusesWorkspaceRootInsideDataDir(t *testing.T) {
	r := installedRig(t)
	ws := filepath.Join(r.layout.Data, "projects")
	if err := os.MkdirAll(filepath.Join(ws, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "app", "main.go"), []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{WorkspaceRoot: ws, UpdateCheck: true}
	cfg.SetRelays(config.DefaultRelays()[0])
	if err := config.Save(r.layout.Config, cfg); err != nil {
		t.Fatal(err)
	}
	bin, data := binBodies(t, r), snapshot(t, r.layout.Data)

	err := r.uninstall(install.UninstallOptions{})

	assertUninstallRefused(t, r, err, bin, data)
	mustContain(t, "error", errText(err), ws, "--keep-data")

	// --keep-data removes no data, so it is allowed.
	if err := r.uninstall(install.UninstallOptions{KeepData: true}); err != nil {
		t.Fatalf("uninstall --keep-data: %v", err)
	}
	if after := snapshot(t, r.layout.Data); !equalSnap(data, after) {
		t.Errorf("data directory changed by uninstall --keep-data")
	}
}

func TestF05_edge_uninstallRefusesWhenSettingsCannotBeRead(t *testing.T) {
	for name, body := range map[string]string{
		"corrupt":     "{not json",
		"empty":       "",
		"unknown key": `{"workspace_root":"/somewhere/else","relay_url":"","update_check":true,"hosted":false,"extra":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := installedRig(t)
			if err := os.WriteFile(r.layout.Config, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			bin, data := binBodies(t, r), snapshot(t, r.layout.Data)

			err := r.uninstall(install.UninstallOptions{})

			assertUninstallRefused(t, r, err, bin, data)
			mustContain(t, "error", errText(err), "--keep-data")
		})
	}
}
