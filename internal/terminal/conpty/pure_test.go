package conpty

import (
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode/utf16"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/terminal"
)

// The pure parts of the Windows backend run on every OS.

var _ terminal.Spawner = (*Spawner)(nil)

// parseCommandLine splits a command line the way CommandLineToArgvW and the Microsoft C
// runtime do: argv[0] is taken verbatim up to the closing quote or the first blank; for
// the other arguments 2n backslashes before a quote give n backslashes and toggle quoting,
// 2n+1 give n backslashes and a literal quote, other backslashes are literal. A composer
// that never emits "" inside a quoted region parses the same under every CRT variant.
func parseCommandLine(s string) []string {
	var args []string
	i := 0
	if strings.HasPrefix(s, `"`) {
		j := strings.IndexByte(s[1:], '"')
		if j < 0 {
			return []string{s[1:]}
		}
		args = append(args, s[1:1+j])
		i = 2 + j
	} else {
		j := strings.IndexAny(s, " \t")
		if j < 0 {
			return []string{s}
		}
		args = append(args, s[:j])
		i = j
	}
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return args
		}
		var b strings.Builder
		inQuote := false
		for i < len(s) {
			c := s[i]
			if c == '\\' {
				n := 0
				for i < len(s) && s[i] == '\\' {
					n++
					i++
				}
				if i < len(s) && s[i] == '"' {
					b.WriteString(strings.Repeat(`\`, n/2))
					if n%2 == 1 {
						b.WriteByte('"')
						i++
					}
					continue
				}
				b.WriteString(strings.Repeat(`\`, n))
				continue
			}
			if c == '"' {
				inQuote = !inQuote
				i++
				continue
			}
			if !inQuote && (c == ' ' || c == '\t') {
				break
			}
			b.WriteByte(c)
			i++
		}
		args = append(args, b.String())
	}
}

func TestF09_A3_commandLineGoldens(t *testing.T) {
	cases := []struct {
		path string
		args []string
		want string
	}{
		{`C:\Windows\System32\cmd.exe`, nil, `C:\Windows\System32\cmd.exe`},
		{`C:\Program Files\PowerShell\7\pwsh.exe`, nil, `"C:\Program Files\PowerShell\7\pwsh.exe"`},
		{`C:\Program Files\Git\bin\bash.exe`, []string{"--login", "-i"}, `"C:\Program Files\Git\bin\bash.exe" --login -i`},
		{`C:\Windows\system32\wsl.exe`, []string{"-d", "Ubuntu-22.04"}, `C:\Windows\system32\wsl.exe -d Ubuntu-22.04`},
		{`C:\x\a.exe`, []string{""}, `C:\x\a.exe ""`},
		{`C:\x\a.exe`, []string{"a b"}, `C:\x\a.exe "a b"`},
		{`C:\x\a.exe`, []string{`C:\dir with space\`}, `C:\x\a.exe "C:\dir with space\\"`},
	}
	for _, c := range cases {
		got, err := commandLine(c.path, c.args)
		if err != nil {
			t.Errorf("commandLine(%q, %q): %v", c.path, c.args, err)
			continue
		}
		if got != c.want {
			t.Errorf("commandLine(%q, %q) = %q, want %q", c.path, c.args, got, c.want)
		}
	}
}

// User-controlled arguments must come back as exactly the same argv: no argument can be
// split, merged or turned into an option of its own.
func TestF09_A3_commandLineRoundTripsHostileArgs(t *testing.T) {
	hostile := []string{
		"", " ", "a b", `a"b`, `a\"b`, `a\\"b`, `\`, `\\`, `a\`, `a b\`, `a b\\`, `"`, `""`,
		`" -c "evil`, `x" --exec "calc`, `\" & calc & \"`, "tab\there", `&|<>^%!()`,
		"-d", "--", "  leading", "trailing  ", `C:\dir with space\`, `\\server\share\`,
		"ünïcødé 😀", "%PATH%", "$env:PATH", "`whoami`",
	}
	paths := []string{`C:\Windows\System32\wsl.exe`, `C:\Program Files\Git\bin\bash.exe`, "cmd.exe"}
	for _, p := range paths {
		for _, a := range hostile {
			args := []string{"-d", a, "tail"}
			line, err := commandLine(p, args)
			if err != nil {
				t.Errorf("commandLine(%q, %q): %v", p, args, err)
				continue
			}
			got := parseCommandLine(line)
			want := append([]string{p}, args...)
			if !slices.Equal(got, want) {
				t.Errorf("commandLine(%q, %q) = %q parses as %q", p, args, line, got)
			}
		}
		line, err := commandLine(p, hostile)
		if err != nil {
			t.Errorf("commandLine(%q, all hostile): %v", p, err)
			continue
		}
		if got, want := parseCommandLine(line), append([]string{p}, hostile...); !slices.Equal(got, want) {
			t.Errorf("all hostile args at once: %q parses as %q", line, got)
		}
	}
}

func TestF09_A3_commandLineRejectsUnquotableInputWithoutEcho(t *testing.T) {
	const secret = "TOPSECRETVALUE"
	cases := []struct {
		name string
		path string
		args []string
	}{
		{"empty path", "", nil},
		{"quote in path", `C:\a"b\x.exe`, nil},
		{"NUL in path", "C:\\x\x00" + secret + ".exe", nil},
		{"NUL in arg", `C:\x\a.exe`, []string{"ok", secret + "\x00tail"}},
	}
	for _, c := range cases {
		line, err := commandLine(c.path, c.args)
		if err == nil {
			t.Errorf("%s: commandLine = %q, want an error", c.name, line)
			continue
		}
		if err == errNotImplemented {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "tail") {
			t.Errorf("%s: the error repeats the argument", c.name)
		}
	}
}

// effective returns the value the child sees for name: the last entry whose name matches
// case-insensitively, as Windows treats environment names.
func effective(env []string, name string) (string, bool) {
	val, ok := "", false
	for _, kv := range env {
		k, v := splitEnv(kv)
		if strings.EqualFold(k, name) {
			val, ok = v, true
		}
	}
	return val, ok
}

// splitEnv splits at the first '=' after the first character, so "=C:=C:\x" has the
// name "=C:".
func splitEnv(kv string) (string, string) {
	if i := strings.IndexByte(kv[min(1, len(kv)):], '='); i >= 0 {
		i += min(1, len(kv))
		return kv[:i], kv[i+1:]
	}
	return kv, ""
}

func TestF09_A3_childEnvFiltersBrandPrefixAndAddsTerm(t *testing.T) {
	prefix := brand.EnvPrefix
	lower := strings.ToLower(prefix)
	mixed := strings.ToUpper(prefix[:1]) + strings.ToLower(prefix[1:])
	daemon := []string{
		`Path=C:\daemon`,
		prefix + "TOKEN=hidden1",
		lower + "other=hidden2",
		mixed + "Third=hidden3",
		"TERM=dumb",
		"COLORTERM=no",
		`USERPROFILE=C:\Users\u`,
		`=C:=C:\work`,
	}
	extra := []string{`PATH=C:\member`, "MEMBER_X=1"}
	got := childEnv(daemon, extra)

	for _, kv := range got {
		k, _ := splitEnv(kv)
		if strings.HasPrefix(strings.ToUpper(k), strings.ToUpper(prefix)) {
			t.Errorf("brand-prefixed variable %q reaches the child", k)
		}
		if strings.Contains(kv, "hidden") {
			t.Errorf("a brand-prefixed value reaches the child")
		}
	}
	want := map[string]string{
		"PATH":        `C:\member`, // spec.Env wins over the daemon environment
		"MEMBER_X":    "1",
		"USERPROFILE": `C:\Users\u`,
		"=C:":         `C:\work`,
		"TERM":        "xterm-256color",
		"COLORTERM":   "truecolor",
	}
	for k, v := range want {
		if g, ok := effective(got, k); !ok || g != v {
			t.Errorf("child sees %s=%q (present %v), want %q", k, g, ok, v)
		}
	}
}

func encode(s string) []uint16 { return utf16.Encode([]rune(s)) }

func TestF09_A3_envBlockGoldenSortedDedupedNulTerminated(t *testing.T) {
	in := []string{
		"b=2",
		"A_B=x",
		"AB=y",
		`=C:=C:\w`,
		"a=1",
		`Path=C:\one`,
		`PATH=C:\two`,
		"uni=é😀",
		"X=1",
		"X=2",
	}
	// Case-insensitive ordinal order compares upper-cased names ('_' 0x5F sorts after
	// 'B' 0x42); a later entry replaces an earlier one whose name differs only in case.
	want := encode("=C:=C:\\w\x00a=1\x00AB=y\x00A_B=x\x00b=2\x00PATH=C:\\two\x00uni=é😀\x00X=2\x00\x00")
	got, err := envBlock(in)
	if err != nil {
		t.Fatalf("envBlock: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("envBlock =\n%q\nwant\n%q", string(utf16.Decode(got)), string(utf16.Decode(want)))
	}
}

func TestF09_A3_envBlockEmptyIsTwoNULs(t *testing.T) {
	for _, in := range [][]string{nil, {}} {
		got, err := envBlock(in)
		if err != nil {
			t.Fatalf("envBlock(%q): %v", in, err)
		}
		if !slices.Equal(got, []uint16{0, 0}) {
			t.Fatalf("envBlock(%q) = %v, want [0 0]", in, got)
		}
	}
}

func TestF09_A3_envBlockOfChildEnvKeepsTermLast(t *testing.T) {
	got, err := envBlock(childEnv([]string{"TERM=dumb", "term=vt100"}, []string{"Term=ansi"}))
	if err != nil {
		t.Fatalf("envBlock: %v", err)
	}
	s := string(utf16.Decode(got))
	if !strings.HasSuffix(s, "\x00\x00") {
		t.Fatalf("block not terminated by two NULs")
	}
	entries := strings.Split(strings.TrimSuffix(s, "\x00\x00"), "\x00")
	var terms []string
	for _, e := range entries {
		if k, _ := splitEnv(e); strings.EqualFold(k, "TERM") {
			terms = append(terms, e)
		}
	}
	if !slices.Equal(terms, []string{"TERM=xterm-256color"}) {
		t.Fatalf("TERM entries = %q, want exactly [TERM=xterm-256color]", terms)
	}
}

func TestF09_A3_envBlockRejectsNULWithoutEcho(t *testing.T) {
	for _, in := range [][]string{
		{"OK=1", "K=TOPSECRET\x00tail"},
		{"K\x00TOPSECRET=tail"},
	} {
		got, err := envBlock(in)
		if err == nil {
			t.Errorf("envBlock accepted a NUL: %v", got)
			continue
		}
		if err == errNotImplemented {
			t.Errorf("envBlock: %v", err)
			continue
		}
		if strings.Contains(err.Error(), "TOPSECRET") || strings.Contains(err.Error(), "tail") {
			t.Errorf("the error repeats the environment entry")
		}
	}
}

func TestF09_A3_exitStatusMapping(t *testing.T) {
	for _, c := range []uint32{0, 1, 3, 7, 255, 256, 0x7fffffff} {
		if got, want := exitStatus(c), (terminal.ExitStatus{Code: int(c)}); got != want {
			t.Errorf("exitStatus(%d) = %+v, want %+v", c, got, want)
		}
	}
	// NTSTATUS-sized codes (STATUS_CONTROL_C_EXIT, access violation) keep all 32 bits:
	// never reported as success, never truncated.
	for _, c := range []uint32{0xC000013A, 0xC0000005, 0xFFFFFFFF} {
		got := exitStatus(c)
		if got.Code == 0 || uint32(got.Code) != c {
			t.Errorf("exitStatus(%#x).Code = %d, want the same 32-bit value", c, got.Code)
		}
	}
}

type otherSignal struct{}

func (otherSignal) String() string { return "other" }
func (otherSignal) Signal()        {}

func TestF09_A3_signalMapping(t *testing.T) {
	cases := []struct {
		sig  os.Signal
		want sigAction
	}{
		{syscall.SIGINT, sigCtrlC},
		{os.Interrupt, sigCtrlC},
		{os.Kill, sigTerminate},
		{syscall.SIGKILL, sigTerminate},
		{otherSignal{}, sigUnsupported},
	}
	for _, c := range cases {
		if got := signalAction(c.sig); got != c.want {
			t.Errorf("signalAction(%v) = %d, want %d", c.sig, got, c.want)
		}
	}
}

// Values from the Windows SDK (winbase.h, winnt.h); x/sys/windows only builds on Windows.
const (
	detachedProcess            = 0x00000008
	createNewConsole           = 0x00000010
	createUnicodeEnvironment   = 0x00000400
	extendedStartupinfoPresent = 0x00080000
	createBreakawayFromJob     = 0x01000000
	createNoWindow             = 0x08000000

	jobLimitBreakawayOK       = 0x00000800
	jobLimitSilentBreakawayOK = 0x00001000
	jobLimitKillOnJobClose    = 0x00002000
)

func TestF09_A3_creationFlagsAttachToPseudoConsole(t *testing.T) {
	f := creationFlags()
	if need := uint32(extendedStartupinfoPresent | createUnicodeEnvironment); f&need != need {
		t.Errorf("creationFlags = %#x, want EXTENDED_STARTUPINFO_PRESENT and CREATE_UNICODE_ENVIRONMENT", f)
	}
	// Each of these detaches the child from the pseudo console or from the job.
	if bad := uint32(detachedProcess | createNewConsole | createNoWindow | createBreakawayFromJob); f&bad != 0 {
		t.Errorf("creationFlags = %#x, has %#x", f, f&bad)
	}
}

func TestF09_A3_jobKillsTreeOnCloseAndForbidsBreakaway(t *testing.T) {
	f := jobLimitFlags()
	if f&jobLimitKillOnJobClose == 0 {
		t.Errorf("jobLimitFlags = %#x, want JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE", f)
	}
	if bad := uint32(jobLimitBreakawayOK | jobLimitSilentBreakawayOK); f&bad != 0 {
		t.Errorf("jobLimitFlags = %#x lets children leave the job", f)
	}
}
