package hosted_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/rpc"
)

func m32s13Files(t *testing.T) hosted.PackageFiles {
	t.Helper()
	dir := t.TempDir()
	return hosted.PackageFiles{List: filepath.Join(dir, "data", "list"), State: filepath.Join(dir, "state.json")}
}

func m32s13Write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func m32s13Read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// m32s13Symlink needs SeCreateSymbolicLinkPrivilege on Windows, which the CI runner has.
func m32s13Symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
}

func m32s13Names(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("pkg%02d", i)
	}
	return names
}

func TestF32_aRefusedPackageListLeavesTheFileUnchanged(t *testing.T) {
	for name, list := range map[string][]string{
		"upper case":         {"Ripgrep"},
		"one character":      {"a"},
		"starts with a dash": {"-rf"},
		"space":              {"rip grep"},
		"line break":         {"ripgrep\nfoo"},
		"path":               {"../etc"},
		"64 characters":      {strings.Repeat("a", 64)},
		"empty name":         {""},
		"one bad among good": {"jq", "UPPER"},
		"a double":           {"jq", "ripgrep", "jq"},
		"51 names":           m32s13Names(51),
	} {
		t.Run(name, func(t *testing.T) {
			f := m32s13Files(t)
			m32s13Write(t, f.List, "curl\n")
			_, err := f.Set(list)
			var e *rpc.Error
			if !errors.As(err, &e) || e.DataCode != "invalid_argument" {
				t.Errorf("Set = %v, want invalid_argument", err)
			}
			if got := m32s13Read(t, f.List); got != "curl\n" {
				t.Errorf("the list is %q, want it unchanged", got)
			}
		})
	}
}

func TestF32_setReplacesTheWholeListSorted(t *testing.T) {
	f := m32s13Files(t)
	if _, err := f.Set([]string{"zsh", "g++", "libssl-dev", "python3.12"}); err != nil {
		t.Fatal(err)
	}
	if got, want := m32s13Read(t, f.List), "g++\nlibssl-dev\npython3.12\nzsh\n"; got != want {
		t.Errorf("list %q, want %q", got, want)
	}
	res, err := f.Set([]string{"jq"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []hosted.Package{{Name: "jq", State: hosted.PackagePending}}; !slices.Equal(res.Packages, want) || !res.RestartNeeded {
		t.Errorf("answer %+v, want %v and a restart", res, want)
	}
	entries, err := os.ReadDir(filepath.Dir(f.List))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("%d files beside the list, want the list alone", len(entries))
	}
	if res, err = f.Set(m32s13Names(hosted.MaxPackages)); err != nil || len(res.Packages) != hosted.MaxPackages {
		t.Errorf("50 names: %d packages, %v", len(res.Packages), err)
	}
	if res, err = f.Set([]string{}); err != nil || len(res.Packages) != 0 || res.RestartNeeded {
		t.Errorf("an empty list: %+v, %v", res, err)
	}
	if got := m32s13Read(t, f.List); got != "" {
		t.Errorf("list %q, want empty", got)
	}
}

func TestF32_thePackageStatesAndRestartNeeded(t *testing.T) {
	p := func(name string, st hosted.PackageState) hosted.Package { return hosted.Package{Name: name, State: st} }
	for name, c := range map[string]struct {
		list, state string // "": no file
		want        []hosted.Package
		restart     bool
	}{
		"no files":        {"", "", []hosted.Package{}, false},
		"installed":       {"jq\n", `{"packages":{"jq":"installed"}}`, []hosted.Package{p("jq", hosted.PackageInstalled)}, false},
		"failed":          {"foo\n", `{"packages":{"foo":"failed"}}`, []hosted.Package{p("foo", hosted.PackageFailed)}, false},
		"pending":         {"jq\n", `{"packages":{}}`, []hosted.Package{p("jq", hosted.PackagePending)}, true},
		"no state":        {"jq\n", "", []hosted.Package{p("jq", hosted.PackagePending)}, true},
		"removing":        {"", `{"packages":{"jq":"installed"}}`, []hosted.Package{p("jq", hosted.PackageRemoving)}, true},
		"failed off list": {"", `{"packages":{"foo":"failed"}}`, []hosted.Package{}, false},
		"three states":    {"c\nbb\naa\n", `{"packages":{"aa":"installed","bb":"failed","dd":"installed"}}`, []hosted.Package{
			p("aa", hosted.PackageInstalled), p("bb", hosted.PackageFailed), p("dd", hosted.PackageRemoving),
		}, true},
		"state is not JSON":       {"jq\n", `{"packages":`, []hosted.Package{p("jq", hosted.PackagePending)}, true},
		"state of another shape":  {"jq\n", `{"packages":["jq"]}`, []hosted.Package{p("jq", hosted.PackagePending)}, true},
		"state with another word": {"jq\n", `{"packages":{"jq":"installed","x1":"removing"}}`, []hosted.Package{p("jq", hosted.PackagePending)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := m32s13Files(t)
			if c.list != "" {
				m32s13Write(t, f.List, c.list)
			}
			if c.state != "" {
				m32s13Write(t, f.State, c.state)
			}
			res, err := f.Get()
			if err != nil {
				t.Fatal(err)
			}
			// "c" is one character, so it is not a package name and is left out.
			if res.Packages == nil || !slices.Equal(res.Packages, c.want) || res.RestartNeeded != c.restart {
				t.Errorf("Get = %+v, want %v and restart_needed %v", res, c.want, c.restart)
			}
		})
	}
}

func TestF32_aSymbolicLinkAsTheListIsNotFollowed(t *testing.T) {
	f := m32s13Files(t)
	target := filepath.Join(t.TempDir(), "elsewhere")
	m32s13Write(t, target, "ripgrep\n")
	m32s13Symlink(t, target, f.List)
	res, err := f.Get()
	if err != nil || len(res.Packages) != 0 {
		t.Errorf("Get = %+v, %v; want nothing from behind the link", res, err)
	}
	if _, err := f.Set([]string{"jq"}); err != nil {
		t.Fatal(err)
	}
	if got := m32s13Read(t, target); got != "ripgrep\n" {
		t.Errorf("the target of the link is %q, want it unchanged", got)
	}
	info, err := os.Lstat(f.List)
	if err != nil || !info.Mode().IsRegular() {
		t.Errorf("the list is not a plain file after Set: %v", err)
	}
}

func TestF32_aSymbolicLinkAsTheStateIsNotFollowed(t *testing.T) {
	f := m32s13Files(t)
	m32s13Write(t, f.List, "jq\n")
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	m32s13Write(t, target, `{"packages":{"jq":"installed","foo":"installed"}}`)
	m32s13Symlink(t, target, f.State)
	res, err := f.Get()
	want := []hosted.Package{{Name: "jq", State: hosted.PackagePending}}
	if err != nil || !slices.Equal(res.Packages, want) {
		t.Errorf("Get = %+v, %v; want %v", res, err, want)
	}
}

// m32s13Daemon is a daemon with the module of the hosted methods on its own fake clock.
func m32s13Daemon(t *testing.T, config string, o daemon.HostedAdmin) (*server, *clock.Fake) {
	t.Helper()
	clk := clock.NewFake(start)
	o.Clock = clk
	keys := daemon.Module{Name: "identity", Order: daemon.OrderCore + 1, Init: func(d *daemon.Deps) error {
		srv, err := identity.Generate()
		if err != nil {
			return err
		}
		return daemon.Provide(d, srv)
	}}
	return startServer(t, config, keys, daemon.HostedAdminModule(o)), clk
}

// m32s13Call asks the daemon's router as the owner and returns the result and the error code.
func m32s13Call(t *testing.T, s *server, method, params string) (result, code string) {
	t.Helper()
	router, ok := daemon.Lookup[*rpc.Router](s.deps)
	if !ok {
		t.Fatal("no router")
	}
	out := router.Serve(context.Background(), admin{},
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
	var a struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Data struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &a); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	if a.Error != nil {
		code = a.Error.Data.Code
	}
	return string(a.Result), code
}

// m32s13Armed waits until n timers are armed on clk.
func m32s13Armed(t *testing.T, clk *clock.Fake, n int) {
	t.Helper()
	for deadline := time.Now().Add(wait); clk.Pending() != n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d timers armed, want %d", clk.Pending(), n)
		}
	}
}

func TestF32_thePackageMethodsOfAHostedServer(t *testing.T) {
	files := m32s13Files(t)
	s, _ := m32s13Daemon(t, hostedConfig, daemon.HostedAdmin{Files: files})
	res, code := m32s13Call(t, s, "server.packages.set", `{"packages":["ripgrep","jq"]}`)
	want := `{"packages":[{"name":"jq","state":"pending"},{"name":"ripgrep","state":"pending"}],"restart_needed":true}`
	if code != "" || res != want {
		t.Errorf("set = %s %q, want %s", res, code, want)
	}
	if got, code := m32s13Call(t, s, "server.packages.get", `{}`); code != "" || got != want {
		t.Errorf("get = %s %q, want %s", got, code, want)
	}
	if _, code := m32s13Call(t, s, "server.packages.set", `{"packages":["jq","jq"]}`); code != "invalid_argument" {
		t.Errorf("a double answered %q, want invalid_argument", code)
	}
	if got := m32s13Read(t, files.List); got != "jq\nripgrep\n" {
		t.Errorf("list %q", got)
	}
}

func TestF32_restartParksAnswersAndExitsWith91(t *testing.T) {
	s, clk := m32s13Daemon(t, hostedConfig, daemon.HostedAdmin{Files: m32s13Files(t)})
	m32s13Armed(t, clk, 1) // the report's look

	res, code := m32s13Call(t, s, "server.restart", `{}`)
	if code != "" || res != `{"sessions_to_park":1}` {
		t.Fatalf("restart = %s %q", res, code)
	}
	var state string
	if err := s.db.QueryRowContext(context.Background(), `SELECT state FROM sessions WHERE id = ?`, sessionID).
		Scan(&state); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if state != "parked" {
		t.Errorf("session %q, want parked", state)
	}
	if s.ended() {
		t.Fatal("the daemon stopped before the answer could leave")
	}
	if _, code := m32s13Call(t, s, "server.restart", `{}`); code != "conflict" {
		t.Errorf("a second restart answered %q, want conflict", code)
	}

	clk.Advance(500 * time.Millisecond)
	select {
	case <-s.done:
	case <-time.After(wait):
		t.Fatal("the daemon did not exit")
	}
	var exit *daemon.ExitError
	if !errors.As(s.err, &exit) || exit.Code != 91 {
		t.Errorf("Run = %v, want exit code 91", s.err)
	}
}

func TestF32_aStopForAnotherReasonEndsTheRestart(t *testing.T) {
	s, clk := m32s13Daemon(t, hostedConfig, daemon.HostedAdmin{Files: m32s13Files(t)})
	m32s13Armed(t, clk, 1)
	if _, code := m32s13Call(t, s, "server.restart", `{}`); code != "" {
		t.Fatalf("restart answered %q", code)
	}
	s.deps.Exit(0)
	select {
	case <-s.done:
	case <-time.After(wait):
		t.Fatal("the daemon did not stop")
	}
	if s.err != nil {
		t.Errorf("Run = %v, want nil", s.err)
	}
}

func TestF32_aServerThatIsNotHostedReadsNoFileAndReportsNothing(t *testing.T) {
	for _, config := range []string{`{}`, `{"hosted":false}`} {
		files := m32s13Files(t)
		m32s13Write(t, files.List, "jq\n")
		s, clk := m32s13Daemon(t, config, daemon.HostedAdmin{Files: files})
		for method, params := range map[string]string{
			"server.packages.get": `{}`,
			"server.packages.set": `{"packages":["ripgrep"]}`,
			"server.restart":      `{}`,
		} {
			if res, code := m32s13Call(t, s, method, params); code != "unavailable" || res != "" {
				t.Errorf("%s: %s answered %q with %s, want unavailable", config, method, code, res)
			}
		}
		if got := m32s13Read(t, files.List); got != "jq\n" {
			t.Errorf("%s: list %q, want it unchanged", config, got)
		}
		// No timer means no report loop, so no request.
		if n := clk.Pending(); n != 0 {
			t.Errorf("%s: %d timers armed", config, n)
		}
	}
}
