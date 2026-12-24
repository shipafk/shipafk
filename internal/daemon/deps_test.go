package daemon_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/hosted"
)

// S66a (SPEC 3.3 allowed and forbidden dependencies; DEPS-TRANSITIVE option 1): the
// production binaries link only the modules SPEC 3.3 lists, their transitive modules and
// the main module. Tool-only modules (staticcheck, govulncheck and what they pull in:
// telemetry, x/tools, x/vuln, honnef.co) must never be linked into a binary.

// spec33 are the modules of the SPEC 3.3 core table. pgx and mysql (M5) are allowed in
// advance; their own transitive modules are added by the slice that first imports them.
var spec33 = []string{
	"github.com/coder/websocket",
	"github.com/creack/pty",
	"golang.org/x/sys",
	"golang.org/x/crypto",
	"github.com/flynn/noise",
	"modernc.org/sqlite",
	"github.com/jackc/pgx/v5",
	"github.com/go-sql-driver/mysql",
	"rsc.io/qr",
}

// transitive are the modules linked only because a SPEC 3.3 module needs them, taken from
// `go list -deps ./cmd/...` at S66a:
//   - golang.org/x/net and golang.org/x/text: x/crypto/acme/autocert imports x/net/idna,
//     which imports x/text (unicode norm and bidi tables);
//   - modernc.org/libc, modernc.org/mathutil, modernc.org/memory: the ccgo-translated C
//     runtime and helpers of modernc.org/sqlite (this is what keeps sqlite free of cgo);
//   - github.com/dustin/go-humanize, github.com/google/uuid, github.com/mattn/go-isatty,
//     github.com/ncruces/go-strftime, github.com/remyoudompheng/bigfft: imported by
//     modernc.org/sqlite or modernc.org/libc themselves;
//   - github.com/jackc/pgpassfile, github.com/jackc/pgservicefile: imported by
//     github.com/jackc/pgx/v5/pgconn; filippo.io/edwards25519: imported by
//     github.com/go-sql-driver/mysql (both drivers are first linked by internal/db).
var transitive = []string{
	"golang.org/x/net",
	"golang.org/x/text",
	"modernc.org/libc",
	"modernc.org/mathutil",
	"modernc.org/memory",
	"github.com/dustin/go-humanize",
	"github.com/google/uuid",
	"github.com/mattn/go-isatty",
	"github.com/ncruces/go-strftime",
	"github.com/remyoudompheng/bigfft",
	"github.com/jackc/pgpassfile",
	"github.com/jackc/pgservicefile",
	"filippo.io/edwards25519",
}

// toolOnly must never appear in a binary (they come from the tool directives).
var toolOnly = []string{"golang.org/x/telemetry", "honnef.co/go/tools", "golang.org/x/vuln"}

// foreignModules returns, sorted, the modules in linked that are neither the main module,
// nor SPEC 3.3, nor a listed transitive module; a tool-only module is reported as such.
func foreignModules(linked []string, main string) []string {
	var out []string
	for _, m := range linked {
		switch {
		case m == "" || m == main:
		case slices.Contains(toolOnly, m):
			out = append(out, m+" (tool-only module linked into a binary)")
		case slices.Contains(spec33, m), slices.Contains(transitive, m):
		default:
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return out
}

func TestB_dependencyAllowlistOverGoListDepsCmd(t *testing.T) {
	run := func(goos string, args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = root
		// Production binaries only, as the gate builds them: no cgo, no network, no tests.
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH=amd64", "GOPROXY=off")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("GOOS=%s go %s: %v\n%s", goos, strings.Join(args, " "), err, stderr.String())
		}
		return string(out)
	}
	// The linked set differs per OS (uuid on Unix, isatty on darwin and windows): check all three.
	for _, goos := range []string{"linux", "darwin", "windows"} {
		main := strings.TrimSpace(run(goos, "list", "-f", "{{.Module.Path}}", "./cmd/daemon"))
		linked := strings.Fields(run(goos, "list", "-deps", "-f", "{{with .Module}}{{.Path}}{{end}}", "./cmd/..."))
		if main == "" || !slices.Contains(linked, main) {
			t.Fatalf("%s: main module %q is not in the go list output %v", goos, main, linked)
		}
		for _, want := range []string{"github.com/coder/websocket", "modernc.org/sqlite", "github.com/flynn/noise"} {
			if !slices.Contains(linked, want) {
				t.Fatalf("%s: go list -deps ./cmd/... does not list %s: the command did not see the binaries", goos, want)
			}
		}
		for _, m := range toolOnly {
			if slices.Contains(linked, m) {
				t.Errorf("%s: %s is linked into a production binary", goos, m)
			}
		}
		if bad := foreignModules(linked, main); len(bad) != 0 {
			t.Errorf("%s: modules outside SPEC 3.3 and its transitive list are linked into the binaries:\n  %s", goos, strings.Join(bad, "\n  "))
		}
	}
}

// Exit ends Run without the context ending: every stop function runs once, the first code
// wins, and a failing stop function is an error instead of the asked code.
func TestF32_depsExit(t *testing.T) {
	boom := errors.New("stop boom")
	for _, c := range []struct {
		name    string
		codes   []int
		stopErr error
		want    int // 0: no *daemon.ExitError
	}{
		{"restart", []int{hosted.ExitRestart}, nil, 91},
		{"idle", []int{hosted.ExitIdle}, nil, 90},
		{"second call changes nothing", []int{hosted.ExitRestart, 12}, nil, 91},
		{"first call wins with 0", []int{0, hosted.ExitRestart}, nil, 0},
		{"a failing stop wins over the code", []int{hosted.ExitRestart}, boom, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var r rec
			asker := daemon.Module{Name: "asker", Order: 20, Init: func(d *daemon.Deps) error {
				d.OnStop(func() error { r.add("stop:asker"); d.Exit(13); return nil })
				for _, code := range c.codes {
					d.Exit(code)
				}
				return nil
			}}
			opts := daemon.Options{Layout: layoutIn(t.TempDir()), Geteuid: func() int { return 1000 }}
			ctx, cancel := context.WithTimeout(context.Background(), wait)
			defer cancel()
			err := daemon.Run(ctx, opts, []daemon.Module{mod(&r, "first", 10, nil, c.stopErr), asker})
			if ctx.Err() != nil {
				t.Fatal("Run returned only when the context ended")
			}
			var exit *daemon.ExitError
			switch {
			case c.stopErr != nil:
				if !errors.Is(err, boom) || errors.As(err, &exit) {
					t.Errorf("Run = %v, want the stop error alone", err)
				}
			case c.want == 0:
				if err != nil {
					t.Errorf("Run = %v, want nil", err)
				}
			case !errors.As(err, &exit) || exit.Code != c.want:
				t.Errorf("Run = %v, want an ExitError with code %d", err, c.want)
			}
			if got, want := r.get(), []string{"init:first", "stop:asker", "stop:first"}; !slices.Equal(got, want) {
				t.Errorf("events = %v, want %v", got, want)
			}
		})
	}
}

// The check function must reject what it is there for: a foreign module, each tool-only
// module, a lookalike path, and accept the allowed ones.
func TestB_dependencyAllowlistCheckRejectsForeignModules(t *testing.T) {
	const main = "example.invalid/main"
	cases := []struct {
		linked []string
		bad    string // "" means accepted
	}{
		{[]string{main, "github.com/coder/websocket", "modernc.org/libc", "golang.org/x/net"}, ""},
		{[]string{main, "github.com/spf13/cobra"}, "github.com/spf13/cobra"},
		{[]string{main, "github.com/gin-gonic/gin"}, "github.com/gin-gonic/gin"},
		{[]string{main, "google.golang.org/grpc"}, "google.golang.org/grpc"},
		{[]string{main, "go.uber.org/zap"}, "go.uber.org/zap"},
		{[]string{main, "golang.org/x/telemetry"}, "golang.org/x/telemetry (tool-only"},
		{[]string{main, "honnef.co/go/tools"}, "honnef.co/go/tools (tool-only"},
		{[]string{main, "golang.org/x/vuln"}, "golang.org/x/vuln (tool-only"},
		{[]string{main, "golang.org/x/tools"}, "golang.org/x/tools"},
		{[]string{main, "modernc.org/sqlite/lib"}, "modernc.org/sqlite/lib"}, // a module path, never a package path
		{[]string{main, "github.com/coder/websocket2"}, "github.com/coder/websocket2"},
		{[]string{"example.invalid/other"}, "example.invalid/other"}, // another main module is foreign
	}
	for _, c := range cases {
		got := strings.Join(foreignModules(c.linked, main), "\n")
		switch {
		case c.bad == "" && got != "":
			t.Errorf("%v: rejected %q", c.linked, got)
		case c.bad != "" && !strings.Contains(got, c.bad):
			t.Errorf("%v: result %q does not report %q", c.linked, got, c.bad)
		}
	}
}
