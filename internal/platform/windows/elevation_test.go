package windows_test

import (
	"errors"
	"go/build"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/windows"
)

// F-05 Behavior: the daemon refuses to run as Administrator unless forced. The decision is
// pure; reading the token is Elevated() in system_windows_test.go.

func TestF05_A1_elevatedProcessRefusedUnlessForced(t *testing.T) {
	for _, c := range []struct{ elevated, force bool }{{false, false}, {false, true}, {true, true}} {
		if err := windows.CheckNotElevated(c.elevated, c.force); err != nil {
			t.Errorf("CheckNotElevated(elevated=%v, force=%v) = %v, want nil", c.elevated, c.force, err)
		}
	}
	err := windows.CheckNotElevated(true, false)
	if !errors.Is(err, platform.ErrRunAsRoot) {
		t.Fatalf("CheckNotElevated(elevated, not forced) = %v, want an error wrapping platform.ErrRunAsRoot", err)
	}
	for _, w := range []string{"Administrator", "--force-root"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("refusal %q does not mention %q", err, w)
		}
	}
}

// The leaf package internal/platform/all registers this package on Windows only, and no
// untagged file here imports x/sys/windows (so the package builds and its pure parts run on
// every host). go/build applies the GOOS file-name rules without compiling anything.
func TestF05_A1_allPackageImportsWindowsPlatformOnWindowsOnly(t *testing.T) {
	self := reflect.TypeOf(windows.Config{}).PkgPath()
	allDir := filepath.Join("..", "all")
	for _, c := range []struct {
		goos, arch string
		want       bool
	}{{"windows", "amd64", true}, {"windows", "arm64", true}, {"linux", "amd64", false}, {"darwin", "arm64", false}} {
		ctx := build.Default
		ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = c.goos, c.arch, false
		p, err := ctx.ImportDir(allDir, 0)
		if err != nil {
			t.Fatalf("%s/%s: import %s: %v", c.goos, c.arch, allDir, err)
		}
		if got := slices.Contains(p.Imports, self); got != c.want {
			t.Errorf("%s/%s: internal/platform/all imports %s = %v, want %v (imports %v)", c.goos, c.arch, self, got, c.want, p.Imports)
		}
	}
	for _, goos := range []string{"linux", "darwin"} {
		ctx := build.Default
		ctx.GOOS, ctx.CgoEnabled = goos, false
		p, err := ctx.ImportDir(".", 0)
		if err != nil {
			t.Fatalf("%s: import .: %v", goos, err)
		}
		for _, imp := range slices.Concat(p.Imports, p.TestImports, p.XTestImports) {
			if strings.HasPrefix(imp, "golang.org/x/sys/windows") {
				t.Errorf("an untagged file imports %s: keep system calls in _windows.go files", imp)
			}
		}
	}
}
