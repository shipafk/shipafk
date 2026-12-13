//go:build integration

package main_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
)

// F-03, no numbered AC: a scaled smoke of the soak tool. The literal AC2 (5,000 idle pipes,
// 10 minutes, under 400 MB on a 512 MB instance) is manual and this test does not satisfy
// it. About 500 idle pipes through a child-process relay for 20 s: none drops; the relay's
// memory per pipe is printed, never asserted (this runs under -race).
func TestF03_scaledIdlePipesSmoke(t *testing.T) {
	const pipes, hold = 500, 20 * time.Second
	dir := t.TempDir()
	exe := func(name string) string {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		return filepath.Join(dir, name)
	}
	relayBin, soakBin := exe(brand.RelayBinary), exe("soak")
	build(t, "-o", relayBin, "../../cmd/relay")
	build(t, "-tags", "soak", "-o", soakBin, ".")

	ctx, cancel := context.WithTimeout(context.Background(), hold+2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, soakBin, "-relay", relayBin, "-pipes", strconv.Itoa(pipes), "-duration", hold.String())
	cmd.WaitDelay = 10 * time.Second
	start := time.Now()
	out, err := cmd.CombinedOutput()
	t.Logf("soak output (%v):\n%s", time.Since(start).Round(time.Second), out)
	if err != nil {
		t.Fatalf("soak -pipes %d -duration %v: %v", pipes, hold, err)
	}
	if took := time.Since(start); took < hold {
		t.Errorf("soak returned after %v, want the pipes held for at least %v", took, hold)
	}

	got := lastReport(string(out))
	if got["pipes"] != strconv.Itoa(pipes) || got["drops"] != "0" {
		t.Errorf("report pipes=%q drops=%q, want pipes=%d drops=0", got["pipes"], got["drops"], pipes)
	}
	for _, k := range []string{"relay_rss_bytes", "per_pipe_bytes"} {
		if got[k] == "" {
			t.Errorf("report has no %s= token", k)
		}
	}
	t.Logf("relay per-pipe budget: %s bytes (peak relay RSS %s bytes / %d pipes)", got["per_pipe_bytes"], got["relay_rss_bytes"], pipes)
}

func build(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("go", append([]string{"build"}, args...)...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %v: %v\n%s", args, err, out)
	}
}

// lastReport parses the key=value tokens of the last output line that holds drops=.
func lastReport(out string) map[string]string {
	kv := map[string]string{}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.Contains(lines[i], "drops=") {
			continue
		}
		for _, f := range strings.Fields(lines[i]) {
			if k, v, ok := strings.Cut(f, "="); ok {
				kv[k] = v
			}
		}
		break
	}
	return kv
}
