package direct_test

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/status/doctor"
	"github.com/shipafk/shipafk/internal/transport/direct"
)

// DIRECT-MODE: the Linux 443 hint is registered in doctor.Default by this package (through
// doctor.Register), so the doctor command runs it after the built-in checks. The
// environment is fake: no network, no real home, no real tools.
func TestF04_A1_port443CheckRegisteredInDefaultDoctor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "")
	getenv := func(string) string { return "" }
	env := doctor.Env{
		GOOS:   runtime.GOOS,
		Layout: platform.Paths(runtime.GOOS, getenv, home),
		Run: func(string, ...string) ([]byte, int, error) {
			return []byte("git version 2.43.0\n"), 0, nil
		},
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
		Get: func(context.Context, string) (*http.Response, error) {
			return nil, errors.New("offline in tests")
		},
		Disk: func(string) (uint64, uint64, error) { return 50 << 30, 100 << 30, nil },
		Now:  time.Now,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	n := 0
	for _, it := range doctor.Default.Run(ctx, env).Items {
		if it.Name == direct.CheckPort443 {
			n++
		}
	}
	if n != 1 {
		t.Errorf("doctor.Default ran the %q check %d times, want exactly once", direct.CheckPort443, n)
	}
}

// The registration above only reaches users when both binaries link this package: the CLI
// (which runs doctor) and the daemon (which starts the listener).
func TestF04_A1_cliAndDaemonBinariesLinkTheDirectPackage(t *testing.T) {
	root, mod := moduleRoot(t)
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go tool not on PATH: %v", err)
	}
	want := mod + "/internal/transport/direct"
	for _, bin := range []string{"cmd/cli", "cmd/daemon"} {
		cmd := exec.Command(goTool, "list", "-deps", "./"+bin)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list -deps ./%s: %v", bin, err)
		}
		found := false
		for _, line := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(line) == want {
				found = true
			}
		}
		if !found {
			t.Errorf("./%s does not link the direct package, so its doctor check or listener never runs", bin)
		}
	}
}

// moduleRoot is the directory holding go.mod above the test and its module path.
func moduleRoot(t *testing.T) (string, string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		f, err := os.Open(filepath.Join(dir, "go.mod"))
		if err == nil {
			defer f.Close()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if m, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "module "); ok {
					return dir, strings.TrimSpace(m)
				}
			}
			t.Fatal("go.mod has no module line")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = parent
	}
}
