package depspin_test

import (
	"runtime/debug"
	"testing"
)

// F-02 pins (SPEC 3.3): the package links every allowed core module that M3 needs, so
// go.mod and go.sum keep them before the feature slices import them. The test binary's
// build info lists the modules that were really linked.
func TestF02_B_depspinLinksEveryPinnedModule(t *testing.T) {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("no build info in the test binary")
	}
	linked := map[string]string{}
	for _, d := range bi.Deps {
		linked[d.Path] = d.Version
	}
	for _, p := range []string{
		"github.com/coder/websocket",
		"github.com/creack/pty",
		"golang.org/x/sys",
		"golang.org/x/crypto",
		"github.com/flynn/noise",
		"modernc.org/sqlite",
		"rsc.io/qr",
	} {
		if linked[p] == "" {
			t.Errorf("module %s is not linked by internal/depspin", p)
		}
	}
}
