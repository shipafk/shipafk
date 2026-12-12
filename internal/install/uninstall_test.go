package install_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/install"
	"github.com/shipafk/shipafk/internal/store"
)

// installedRig is a rig after a successful install with a database the daemon would have
// created.
func installedRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.mustInstall(install.Options{})
	db, err := store.Open(r.layout.DB)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return r
}

func assertServiceGone(t *testing.T, r *rig) {
	t.Helper()
	st, err := r.svc.Status(r.serviceName())
	if err != nil || st.Installed || st.Running {
		t.Errorf("service after uninstall = %+v, %v; want removed", st, err)
	}
}

func assertBinariesGone(t *testing.T, r *rig) {
	t.Helper()
	for _, p := range []string{r.cliPath, r.daemonPath} {
		if exists(p) {
			t.Errorf("binary %s is still there after uninstall", p)
		}
	}
}

func TestF05_edge_uninstallKeepDataLeavesDataDir(t *testing.T) {
	r := installedRig(t)
	keys := snapshot(t, r.layout.Keys)
	config := readFile(t, r.layout.Config)
	db := readFile(t, r.layout.DB)
	adopted := makeAdopted(t, r.home)
	adoptedBefore := snapshot(t, adopted)

	if err := r.uninstall(install.UninstallOptions{KeepData: true}); err != nil {
		t.Fatalf("uninstall --keep-data: %v", err)
	}

	if !exists(r.layout.Data) {
		t.Fatalf("data directory %s is gone after uninstall --keep-data", r.layout.Data)
	}
	if after := snapshot(t, r.layout.Keys); !equalSnap(keys, after) {
		t.Errorf("keys changed or vanished: before %v, after %v", names(keys), names(after))
	}
	if got := readFile(t, r.layout.Config); got != config {
		t.Errorf("config.json changed by uninstall --keep-data")
	}
	if got := readFile(t, r.layout.DB); got != db {
		t.Errorf("the database changed by uninstall --keep-data")
	}
	assertServiceGone(t, r)
	assertBinariesGone(t, r)
	if after := snapshot(t, adopted); !equalSnap(adoptedBefore, after) {
		t.Errorf("adopted folder changed by uninstall")
	}
}

func TestF05_edge_uninstallNeverTouchesAdoptedFolder(t *testing.T) {
	for _, keep := range []bool{true, false} {
		r := installedRig(t)
		ws := filepath.Join(r.home, "workspaces")
		if err := os.MkdirAll(ws, 0o755); err != nil {
			t.Fatal(err)
		}
		inWorkspace := makeAdopted(t, ws)   // adopted from inside the workspace root
		elsewhere := makeAdopted(t, r.home) // adopted from anywhere else under HOME
		beforeA, beforeB := snapshot(t, inWorkspace), snapshot(t, elsewhere)

		if err := r.uninstall(install.UninstallOptions{KeepData: keep}); err != nil {
			t.Fatalf("uninstall (keep data %v): %v", keep, err)
		}
		if after := snapshot(t, inWorkspace); !equalSnap(beforeA, after) {
			t.Errorf("keep data %v: adopted folder in the workspace root changed: before %v, after %v", keep, names(beforeA), names(after))
		}
		if after := snapshot(t, elsewhere); !equalSnap(beforeB, after) {
			t.Errorf("keep data %v: adopted folder under HOME changed: before %v, after %v", keep, names(beforeB), names(after))
		}
	}
}

func TestF05_edge_uninstallWithoutKeepDataRemovesDataDirAndBinariesNotWorkspaceRoot(t *testing.T) {
	r := installedRig(t)
	ws := filepath.Join(r.home, "workspaces")
	if err := os.MkdirAll(filepath.Join(ws, "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "proj", "main.go"), []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}
	wsBefore := snapshot(t, ws)

	// Things the install never created, next to what it did.
	foreignBin := filepath.Join(r.binDir, "othertool")
	foreignSibling := filepath.Join(filepath.Dir(r.layout.Data), "otherapp", "state.db")
	for p, body := range map[string]string{foreignBin: "tool", foreignSibling: "state"} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := r.uninstall(install.UninstallOptions{}); err != nil {
		t.Fatalf("uninstall: %v", err)
	}

	if exists(r.layout.Data) {
		t.Errorf("data directory %s still exists after uninstall without --keep-data", r.layout.Data)
	}
	assertBinariesGone(t, r)
	assertServiceGone(t, r)
	if after := snapshot(t, ws); !equalSnap(wsBefore, after) {
		t.Errorf("workspace root changed: before %v, after %v", names(wsBefore), names(after))
	}
	if got := readFile(t, foreignBin); got != "tool" {
		t.Errorf("a file in the bin directory that install never made changed to %q", got)
	}
	if got := readFile(t, foreignSibling); got != "state" {
		t.Errorf("a sibling application's data changed to %q", got)
	}
}
