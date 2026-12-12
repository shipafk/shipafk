package version_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/version"
)

const root = "../.."

func goRun(t *testing.T, env []string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// runVersion builds the main package pkg (optionally stamped) and returns what
// "<binary> --version" prints on stdout; the child exits at once and touches no state.
func runVersion(t *testing.T, pkg, ldflags string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	args := []string{"build", "-o", bin}
	if ldflags != "" {
		args = append(args, "-ldflags", ldflags)
	}
	goRun(t, []string{"CGO_ENABLED=0"}, append(args, pkg)...)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "XDG_DATA_HOME="+t.TempDir())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s --version: %v", pkg, err)
	}
	return string(out)
}

func TestF05_B_versionStampingDevDefault(t *testing.T) {
	if !strings.Contains(version.Version, "dev") {
		t.Errorf("unstamped Version = %q, want a dev default", version.Version)
	}
	pkg := strings.TrimSpace(goRun(t, nil, "list", "-f", "{{.ImportPath}}", "./internal/version"))
	if pkg == "" {
		t.Fatal("go list found no internal/version package")
	}
	const stamp = "7.8.9-stamped"
	for _, main := range []string{"./cmd/daemon", "./cmd/cli"} {
		t.Run(main, func(t *testing.T) {
			if out := runVersion(t, main, ""); !strings.Contains(out, "dev") {
				t.Errorf("unstamped build prints %q, want the dev default", out)
			}
			out := runVersion(t, main, "-X "+pkg+".Version="+stamp)
			if !strings.Contains(out, stamp) {
				t.Errorf("stamped build prints %q, want %q", out, stamp)
			}
			if strings.Contains(out, "dev") {
				t.Errorf("stamped build still prints the dev default: %q", out)
			}
		})
	}
}
