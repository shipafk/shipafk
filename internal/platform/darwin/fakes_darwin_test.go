package darwin_test

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// No test here touches the real Keychain or launchd. The security tool and launchctl are
// replaced by a small sh wrapper that re-runs this test binary as an in-memory fake; the
// fake records every invocation (arguments, environment and standard input) and keeps its
// keychain items and loaded services in a per-test state directory.

const (
	fakeToolEnv  = "DARWIN_TEST_FAKE_TOOL"
	fakeStateEnv = "DARWIN_TEST_FAKE_STATE"
)

func TestMain(m *testing.M) {
	state := os.Getenv(fakeStateEnv)
	switch os.Getenv(fakeToolEnv) {
	case "":
		os.Exit(m.Run())
	case "security":
		os.Exit(fakeSecurity(state, os.Args[1:]))
	case "launchctl":
		os.Exit(fakeLaunchctl(state, os.Args[1:]))
	}
	os.Exit(2)
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// fakeTool writes an executable named tool that runs the fake with state, and returns
// its absolute path.
func fakeTool(t *testing.T, tool, state string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("test binary: %v", err)
	}
	path := filepath.Join(t.TempDir(), tool)
	script := "#!/bin/sh\nexec /usr/bin/env " + fakeToolEnv + "=" + tool + " " + fakeStateEnv + "=" + shQuote(state) +
		" GORACE=atexit_sleep_ms=0 " + shQuote(exe) + " \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", tool, err)
	}
	return path
}

// invocation is one run of a fake tool.
type invocation struct {
	Tool    string
	Args    []string
	Env     []string
	Stdin   string
	Plist   string // bootstrap only: the plist path given
	Existed bool   // bootstrap only: the plist existed when launchctl ran
}

func record(state string, inv invocation) {
	b, _ := json.Marshal(inv)
	f, err := os.OpenFile(filepath.Join(state, "calls.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

func readCalls(t *testing.T, state string) []invocation {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(state, "calls.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read calls: %v", err)
	}
	var out []invocation
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var inv invocation
		if err := json.Unmarshal([]byte(line), &inv); err != nil {
			t.Fatalf("decode call: %v", err)
		}
		out = append(out, inv)
	}
	return out
}

// setMode makes every later fake run behave as mode ("locked", "nokeychain", "fail", "leaving").
func setMode(t *testing.T, state, mode string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(state, "mode"), []byte(mode), 0o600); err != nil {
		t.Fatalf("set mode: %v", err)
	}
}

func readMode(state string) string {
	b, _ := os.ReadFile(filepath.Join(state, "mode"))
	return string(b)
}

func loadJSON(path string, v any) {
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, v)
	}
}

func saveJSON(path string, v any) {
	b, _ := json.Marshal(v)
	_ = os.WriteFile(path, b, 0o600)
}

// ---- fake security ----

type kcItem struct {
	Service, Account, Label string
	Password                []byte
}

func keychainFile(state string) string { return filepath.Join(state, "keychain.json") }

func readKeychain(t *testing.T, state string) []kcItem {
	t.Helper()
	var items []kcItem
	loadJSON(keychainFile(state), &items)
	return items
}

func writeKeychain(t *testing.T, state string, items []kcItem) {
	t.Helper()
	saveJSON(keychainFile(state), items)
}

// tokenize splits one interactive line: whitespace separates, '...' is literal, "..." and
// a bare backslash escape the next character.
func tokenize(line string) []string {
	var out []string
	var cur strings.Builder
	in, quote, esc := false, byte(0), false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case esc:
			cur.WriteByte(c)
			esc = false
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case c == '\\':
			esc, in = true, true
		case quote == '"':
			if c == '"' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, in = c, true
		case c == ' ' || c == '\t' || c == '\r':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out
}

type secErr struct {
	status int // OSStatus
	fn     string
	msg    string
}

var (
	errNotFound    = &secErr{-25300, "SecKeychainSearchCopyNext", "The specified item could not be found in the keychain."}
	errDuplicate   = &secErr{-25299, "SecKeychainItemCreateFromContent (<default>)", "The specified item already exists in the keychain."}
	errInteraction = &secErr{-25308, "SecKeychainItemCopyContent", "User interaction is not allowed."}
	errNoDefault   = &secErr{-25307, "SecKeychainCopyDefault", "A default keychain could not be found."}
)

// parseOpts splits security-style options; valued names take the next argument.
func parseOpts(args []string, valued string) (map[string]string, []string, bool) {
	opts := map[string]string{}
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(a) == 2 && a[0] == '-' {
			if strings.ContainsRune(valued, rune(a[1])) {
				if i+1 >= len(args) {
					return nil, nil, false
				}
				opts[a] = args[i+1]
				i++
				continue
			}
			opts[a] = ""
			continue
		}
		pos = append(pos, a)
	}
	return opts, pos, true
}

func match(it kcItem, opts map[string]string) bool {
	for flag, want := range map[string]*string{"-s": &it.Service, "-a": &it.Account, "-l": &it.Label} {
		if v, ok := opts[flag]; ok && v != *want {
			return false
		}
	}
	return true
}

func printable(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

func attrs(it kcItem) string {
	return fmt.Sprintf("keychain: \"/Users/fake/Library/Keychains/login.keychain-db\"\nversion: 512\nclass: \"genp\"\nattributes:\n"+
		"    \"acct\"<blob>=%q\n    \"labl\"<blob>=%q\n    \"svce\"<blob>=%q\n", it.Account, it.Label, it.Service)
}

// secCommand runs one security command against items and returns its status.
func secCommand(items *[]kcItem, mode string, cmd []string, stdout, stderr io.Writer, interactive bool) int {
	fail := func(e *secErr) int {
		fmt.Fprintf(stderr, "security: %s: %s\n", e.fn, e.msg)
		if interactive {
			fmt.Fprintf(stderr, "%s: returned %d\n", cmd[0], e.status)
		}
		return e.status & 0xff
	}
	usage := func() int { fmt.Fprintf(stderr, "%s: usage error\n", cmd[0]); return 2 }
	itemCmd := cmd[0] == "add-generic-password" || cmd[0] == "find-generic-password" || cmd[0] == "delete-generic-password"
	switch {
	case mode == "nokeychain":
		return fail(errNoDefault)
	case mode == "locked" && (itemCmd || cmd[0] == "unlock-keychain"):
		return fail(errInteraction)
	}
	switch cmd[0] {
	case "add-generic-password":
		opts, _, ok := parseOpts(cmd[1:], "acCdDjlsTwXGr")
		if !ok {
			return usage()
		}
		var pw []byte
		if x, ok := opts["-X"]; ok {
			b, err := hex.DecodeString(x)
			if err != nil {
				return usage()
			}
			pw = b
		} else if w, ok := opts["-w"]; ok {
			pw = []byte(w)
		} else {
			return usage()
		}
		it := kcItem{Service: opts["-s"], Account: opts["-a"], Label: opts["-l"], Password: pw}
		if it.Label == "" {
			it.Label = it.Service
		}
		for i, old := range *items {
			if old.Service == it.Service && old.Account == it.Account {
				if _, upd := opts["-U"]; !upd {
					return fail(errDuplicate)
				}
				(*items)[i] = it
				return 0
			}
		}
		*items = append(*items, it)
		return 0
	case "find-generic-password", "delete-generic-password":
		opts, _, ok := parseOpts(cmd[1:], "acCdDjlsGr")
		if !ok {
			return usage()
		}
		for i, it := range *items {
			if !match(it, opts) {
				continue
			}
			if cmd[0] == "delete-generic-password" {
				*items = append((*items)[:i], (*items)[i+1:]...)
				fmt.Fprint(stdout, attrs(it))
				return 0
			}
			if _, w := opts["-w"]; w {
				if printable(it.Password) {
					fmt.Fprintln(stdout, string(it.Password))
				} else {
					fmt.Fprintln(stdout, hex.EncodeToString(it.Password))
				}
				return 0
			}
			fmt.Fprint(stdout, attrs(it))
			if _, g := opts["-g"]; g {
				if printable(it.Password) {
					fmt.Fprintf(stderr, "password: %q\n", it.Password)
				} else {
					fmt.Fprintf(stderr, "password: 0x%X\n", it.Password)
				}
			}
			return 0
		}
		return fail(errNotFound)
	case "show-keychain-info", "default-keychain", "login-keychain", "list-keychains":
		fmt.Fprintln(stdout, `    "/Users/fake/Library/Keychains/login.keychain-db"`)
		return 0
	}
	fmt.Fprintf(stderr, "security: unknown command %q\n", cmd[0])
	return 1
}

func fakeSecurity(state string, args []string) int {
	inv := invocation{Tool: "security", Args: args, Env: os.Environ()}
	interactive := false
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		switch args[i] {
		case "-i":
			interactive = true
		case "-p":
			i++
		}
	}
	var cmds [][]string
	if i < len(args) {
		cmds = [][]string{args[i:]}
		interactive = false
	} else if interactive {
		in, _ := io.ReadAll(os.Stdin)
		inv.Stdin = string(in)
		for _, l := range strings.Split(inv.Stdin, "\n") {
			if toks := tokenize(l); len(toks) > 0 {
				cmds = append(cmds, toks)
			}
		}
	}
	record(state, inv)
	var items []kcItem
	loadJSON(keychainFile(state), &items)
	mode := readMode(state)
	code := 0
	for _, c := range cmds {
		code = secCommand(&items, mode, c, os.Stdout, os.Stderr, interactive)
	}
	saveJSON(keychainFile(state), items)
	return code
}

// ---- fake launchctl ----

func launchdFile(state string) string { return filepath.Join(state, "launchd.json") }

// loaded returns the labels the fake launchd has loaded and whether each is running.
func loaded(t *testing.T, state string) map[string]bool {
	t.Helper()
	m := map[string]bool{}
	loadJSON(launchdFile(state), &m)
	return m
}

// leavingFile holds how many more bootstraps fail because launchd still takes the old agent
// down, as it does for a moment after bootout (mode "leaving").
func leavingFile(state string) string { return filepath.Join(state, "leaving.json") }

func fakeLaunchctl(state string, args []string) int {
	inv := invocation{Tool: "launchctl", Args: args, Env: os.Environ()}
	svc := map[string]bool{}
	loadJSON(launchdFile(state), &svc)
	defer saveJSON(launchdFile(state), svc)
	label := func(target string) (string, string) {
		parts := strings.SplitN(target, "/", 3)
		if len(parts) != 3 || parts[0] != "gui" {
			return "", ""
		}
		return parts[2], parts[1]
	}
	notFound := func(l, uid string) int {
		fmt.Fprintf(os.Stderr, "Could not find service %q in domain for user gui: %s\n", l, uid)
		return 113
	}
	if len(args) == 0 {
		record(state, inv)
		return 64
	}
	if readMode(state) == "fail" {
		record(state, inv)
		fmt.Fprintln(os.Stderr, "Bootstrap failed: 5: Input/output error")
		return 5
	}
	switch args[0] {
	case "bootstrap":
		if len(args) != 3 || !strings.HasPrefix(args[1], "gui/") {
			record(state, inv)
			return 64
		}
		inv.Plist = args[2]
		_, err := os.Stat(args[2])
		inv.Existed = err == nil
		record(state, inv)
		l := strings.TrimSuffix(filepath.Base(args[2]), ".plist")
		if !inv.Existed {
			fmt.Fprintln(os.Stderr, "Bootstrap failed: 2: No such file or directory")
			return 2
		}
		var leaving int
		loadJSON(leavingFile(state), &leaving)
		if leaving > 0 {
			saveJSON(leavingFile(state), leaving-1)
		}
		if _, ok := svc[l]; ok || leaving > 0 {
			fmt.Fprintln(os.Stderr, "Bootstrap failed: 5: Input/output error")
			return 5
		}
		svc[l] = true // RunAtLoad
		return 0
	case "bootout":
		record(state, inv)
		var l, uid string
		switch len(args) {
		case 2:
			l, uid = label(args[1])
		case 3:
			l, uid = strings.TrimSuffix(filepath.Base(args[2]), ".plist"), strings.TrimPrefix(args[1], "gui/")
		}
		if _, ok := svc[l]; !ok || l == "" {
			fmt.Fprintln(os.Stderr, "Boot-out failed: 113: Could not find specified service")
			return 113
		}
		delete(svc, l)
		if readMode(state) == "leaving" {
			saveJSON(leavingFile(state), 2)
		}
		_ = uid
		return 0
	case "kickstart", "print", "kill":
		record(state, inv)
		if len(args) < 2 {
			return 64
		}
		l, uid := label(args[len(args)-1])
		running, ok := svc[l]
		if !ok || l == "" {
			return notFound(l, uid)
		}
		switch args[0] {
		case "kickstart":
			svc[l] = true
		case "kill":
			svc[l] = false
		case "print":
			st := "not running"
			if running {
				st = "running\n\tpid = 4242"
			}
			fmt.Printf("gui/%s/%s = {\n\tactive count = 1\n\tstate = %s\n}\n", uid, l, st)
		}
		return 0
	case "enable", "disable", "list":
		record(state, inv)
		return 0
	}
	record(state, inv)
	fmt.Fprintf(os.Stderr, "Unrecognized subcommand: %s\n", args[0])
	return 64
}
