package claudecode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/testkit"
)

func newDetectAdapter(t *testing.T) (*Adapter, *clock.Fake) {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	return New(Options{Home: t.TempDir(), Clock: clk}), clk
}

// stubProgram puts a stub of the agent's program first on PATH.
func stubProgram(t *testing.T, spec testkit.StubSpec) string {
	t.Helper()
	dir := t.TempDir()
	testkit.StubTool(t, dir, program, spec)
	testkit.UsePath(t, dir)
	return dir
}

// scriptProgram writes a stub with its own script into dir, for what StubTool cannot do.
// The scripts use shell built-ins only, so they run with nothing on PATH.
func scriptProgram(t *testing.T, dir, sh, cmd string) {
	t.Helper()
	name, body := program, "#!/bin/sh\n"+sh+"\n"
	if runtime.GOOS == "windows" {
		name, body = program+".cmd", "@echo off\r\n"+cmd+"\r\n"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestF12_4_missingProgramIsErrMissing(t *testing.T) {
	a, _ := newDetectAdapter(t)
	t.Setenv("PATH", t.TempDir())
	if _, err := a.Detect(t.Context()); !errors.Is(err, agent.ErrMissing) {
		t.Errorf("Detect: %v, want ErrMissing", err)
	}
	if _, err := a.AuthStatus(t.Context(), nil); !errors.Is(err, agent.ErrMissing) {
		t.Errorf("AuthStatus: %v, want ErrMissing", err)
	}
}

func TestF12_4_olderVersionIsErrTooOld(t *testing.T) {
	a, _ := newDetectAdapter(t)
	stubProgram(t, testkit.StubSpec{Stdout: "2.1.294 (Claude Code)\n"})
	_, err := a.Detect(t.Context())
	if !errors.Is(err, agent.ErrTooOld) {
		t.Fatalf("Detect: %v, want ErrTooOld", err)
	}
	for _, v := range []string{"2.1.294", "2.1.295"} {
		if !strings.Contains(err.Error(), v) {
			t.Errorf("error %q does not name version %s", err, v)
		}
	}
}

func TestF12_4_minimumVersionIsAccepted(t *testing.T) {
	a, _ := newDetectAdapter(t)
	dir := stubProgram(t, testkit.StubSpec{Stdout: "2.1.295 (Claude Code)\n"})
	got, err := a.Detect(t.Context())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if got.Version != "2.1.295" || filepath.Dir(got.Path) != dir {
		t.Errorf("Detect = %+v, want version 2.1.295 in %s", got, dir)
	}
	if calls := testkit.Calls(t, dir, program); !slices.Equal(calls, []string{"--version"}) {
		t.Errorf("calls %q, want one --version", calls)
	}
}

func TestF12_4_brokenVersionCommandIsErrMissing(t *testing.T) {
	for name, spec := range map[string]testkit.StubSpec{
		"non-zero exit": {Stdout: "2.1.295\n", Exit: 3},
		"no version":    {Stdout: "hello\n"},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := newDetectAdapter(t)
			stubProgram(t, spec)
			if _, err := a.Detect(t.Context()); !errors.Is(err, agent.ErrMissing) {
				t.Errorf("Detect: %v, want ErrMissing", err)
			}
		})
	}
}

func TestF12_4_installerFolderIsSearched(t *testing.T) {
	a, _ := newDetectAdapter(t)
	t.Setenv("PATH", t.TempDir())
	bin := filepath.Join(a.opts.Home, ".local", "bin")
	scriptProgram(t, bin, "echo 2.1.295", "echo 2.1.295")
	got, err := a.Detect(t.Context())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if filepath.Dir(got.Path) != bin {
		t.Errorf("Path %q, want a program in %q", got.Path, bin)
	}
	if argv := a.LoginCommand(nil).Argv; len(argv) == 0 || argv[0] != got.Path {
		t.Errorf("LoginCommand argv %q, want it to start with %q", argv, got.Path)
	}
}

func TestF12_4_successIsCachedForSixtySeconds(t *testing.T) {
	a, clk := newDetectAdapter(t)
	dir := stubProgram(t, testkit.StubSpec{Stdout: "2.1.295\n"})
	detect := func(wantCalls int) {
		t.Helper()
		if _, err := a.Detect(t.Context()); err != nil {
			t.Fatalf("Detect: %v", err)
		}
		if n := len(testkit.Calls(t, dir, program)); n != wantCalls {
			t.Errorf("%d calls, want %d", n, wantCalls)
		}
	}
	detect(1)
	clk.Advance(59 * time.Second)
	detect(1)
	clk.Advance(time.Second)
	detect(2)
}

func TestF12_4_failureIsNotCached(t *testing.T) {
	a, _ := newDetectAdapter(t)
	dir := stubProgram(t, testkit.StubSpec{Stdout: "2.1.294\n"})
	if _, err := a.Detect(t.Context()); !errors.Is(err, agent.ErrTooOld) {
		t.Fatalf("Detect: %v, want ErrTooOld", err)
	}
	testkit.StubTool(t, dir, program, testkit.StubSpec{Stdout: "2.1.295\n"})
	if _, err := a.Detect(t.Context()); err != nil {
		t.Errorf("Detect after the update: %v", err)
	}
}

func TestF12_authStatusReadsTheKeys(t *testing.T) {
	a, _ := newDetectAdapter(t)
	dir := stubProgram(t, testkit.StubSpec{
		Stdout: `{"loggedIn":true,"authMethod":"claude.ai","email":"member@example.com","loginExpiresAt":"2027-03-04T05:06:07Z","new":{"a":1}}`,
	})
	got, err := a.AuthStatus(t.Context(), nil)
	if err != nil {
		t.Fatalf("AuthStatus: %v", err)
	}
	want := agent.AuthState{
		SignedIn: true, Method: "claude.ai", Identity: "member@example.com",
		ExpiresAt: time.Date(2027, 3, 4, 5, 6, 7, 0, time.UTC),
	}
	if got != want {
		t.Errorf("AuthStatus = %+v, want %+v", got, want)
	}
	if calls := testkit.Calls(t, dir, program); !slices.Equal(calls, []string{"auth status"}) {
		t.Errorf("calls %q, want one auth status", calls)
	}
}

func TestF12_authStatusLeavesUnreadableLabelsEmpty(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		want agent.AuthState
	}{
		"broken JSON":   {`{"authMethod":"claude.ai",`, agent.AuthState{SignedIn: true}},
		"not an object": {`[1]`, agent.AuthState{SignedIn: true}},
		"no output":     {"", agent.AuthState{SignedIn: true}},
		"missing keys":  {`{"loggedIn":true}`, agent.AuthState{SignedIn: true}},
		"wrong type":    {`{"email":5,"authMethod":"claude.ai","loginExpiresAt":17}`, agent.AuthState{SignedIn: true, Method: "claude.ai"}},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := newDetectAdapter(t)
			stubProgram(t, testkit.StubSpec{Stdout: tc.out})
			got, err := a.AuthStatus(t.Context(), nil)
			if err != nil {
				t.Fatalf("AuthStatus: %v", err)
			}
			if got != tc.want {
				t.Errorf("AuthStatus = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestF12_5_exitOneIsNotSignedIn(t *testing.T) {
	a, _ := newDetectAdapter(t)
	stubProgram(t, testkit.StubSpec{Stdout: `{"loggedIn":false,"authMethod":"none"}`, Exit: 1})
	got, err := a.AuthStatus(t.Context(), nil)
	if err != nil {
		t.Fatalf("AuthStatus: %v", err)
	}
	if got != (agent.AuthState{}) {
		t.Errorf("AuthStatus = %+v, want the zero state", got)
	}
}

func TestF12_authStatusOtherExitCodeIsAnError(t *testing.T) {
	a, _ := newDetectAdapter(t)
	stubProgram(t, testkit.StubSpec{Stdout: `{"email":"member@example.com"}`, Exit: 2})
	got, err := a.AuthStatus(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), "code 2") {
		t.Fatalf("AuthStatus: %v, want an error naming exit code 2", err)
	}
	if strings.Contains(err.Error(), "example.com") || got != (agent.AuthState{}) {
		t.Errorf("the output reached the result: %+v, %v", got, err)
	}
}

func TestF12_expiryAcceptsATimeOrADate(t *testing.T) {
	for in, want := range map[string]time.Time{
		"2027-03-04T05:06:07Z":     time.Date(2027, 3, 4, 5, 6, 7, 0, time.UTC),
		"2027-03-04T05:06:07.250Z": time.Date(2027, 3, 4, 5, 6, 7, 250_000_000, time.UTC),
		"2027-03-04":               time.Date(2027, 3, 4, 0, 0, 0, 0, time.UTC),
		"":                         {},
		"soon":                     {},
		"1804140367":               {},
		"2027-13-04":               {},
	} {
		if got := expiry(in); !got.Equal(want) {
			t.Errorf("expiry(%q) = %v, want %v", in, got, want)
		}
	}
}

// The stub exits 3 unless the variable of the member's environment reached it.
func TestF12_apiKeyInTheEnvironmentIsKeptAndItsMethodReported(t *testing.T) {
	a, _ := newDetectAdapter(t)
	dir := t.TempDir()
	scriptProgram(t, dir,
		`[ "$ANTHROPIC_API_KEY" = "stub-value" ] || exit 3`+"\n"+`echo '{"authMethod":"api_key"}'`,
		`if not "%ANTHROPIC_API_KEY%"=="stub-value" exit /b 3`+"\r\n"+`echo {"authMethod":"api_key"}`)
	testkit.UsePath(t, dir)
	env := agent.Env{"ANTHROPIC_API_KEY=stub-value"}
	got, err := a.AuthStatus(t.Context(), env)
	if err != nil {
		t.Fatalf("AuthStatus: %v", err)
	}
	if want := (agent.AuthState{SignedIn: true, Method: "api_key"}); got != want {
		t.Errorf("AuthStatus = %+v, want %+v", got, want)
	}
	if !slices.Equal(env, agent.Env{"ANTHROPIC_API_KEY=stub-value"}) {
		t.Error("the member's environment was changed")
	}
}

func TestF12_loginCommandCarriesTheMemberEnvironment(t *testing.T) {
	a, _ := newDetectAdapter(t)
	dir := stubProgram(t, testkit.StubSpec{})
	env := agent.Env{"ANTHROPIC_API_KEY=stub-value", "MEMBER=one"}
	got := a.LoginCommand(env)
	if len(got.Argv) != 3 || filepath.Dir(got.Argv[0]) != dir || !slices.Equal(got.Argv[1:], []string{"auth", "login"}) {
		t.Errorf("Argv %q, want the found program with auth login", got.Argv)
	}
	if !slices.Equal(got.Env, env) {
		t.Error("Env differs from the member's environment")
	}
	if calls := testkit.Calls(t, dir, program); calls != nil {
		t.Errorf("LoginCommand ran the program: %q", calls)
	}
}

func TestF12_cancelledContextIsItsError(t *testing.T) {
	a, _ := newDetectAdapter(t)
	stubProgram(t, testkit.StubSpec{Stdout: "2.1.295\n"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.Detect(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Detect: %v, want context.Canceled", err)
	}
}

func TestF12_3_programOutputReachesNoLogOrError(t *testing.T) {
	secrets := testkit.NewSecrets()
	token := secrets.New(t, "token")
	capture := secrets.NewCapture()
	for name, spec := range map[string]testkit.StubSpec{
		"failing":     {Stdout: token + "\n", Stderr: token + "\n", Exit: 2},
		"signed out":  {Stdout: token + "\n", Stderr: token + "\n", Exit: 1},
		"broken JSON": {Stdout: `{"token":"` + token, Stderr: token + "\n"},
		"old version": {Stdout: "2.1.294 " + token + "\n", Stderr: token + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			a := New(Options{Home: t.TempDir(), Logger: capture.Logger()})
			stubProgram(t, spec)
			env := agent.Env{"ANTHROPIC_API_KEY=" + token}
			_, detectErr := a.Detect(t.Context())
			state, statusErr := a.AuthStatus(t.Context(), env)
			for _, err := range []error{detectErr, statusErr} {
				if err != nil {
					secrets.AssertAbsent(t, "error", []byte(err.Error()))
				}
			}
			secrets.AssertAbsent(t, "state", []byte(state.Method+state.Identity))
		})
	}
	capture.AssertNoSecrets(t)
}
