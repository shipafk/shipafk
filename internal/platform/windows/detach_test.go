package windows_test

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/windows"
)

// Pure and fake-runner tests: they build and run on every host and never run schtasks.

// The real manager can start the update supervisor (F-05, D-56).
var _ platform.Detacher = (*windows.ServiceManager)(nil)

func helperTask() string { return platform.UpdateHelperName("windows") }

// supervisorSpec is the update supervisor as Handoff starts it: a program path with spaces and
// a job path with a space.
func supervisorSpec() platform.DetachSpec {
	return platform.DetachSpec{
		Name:    helperTask(),
		Program: `C:\Program Files\` + brand.DaemonBinary + `\` + brand.DaemonBinary + ".exe",
		Args:    []string{"update-supervise", `C:\Users\alice\AppData\Local\state dir\run\update-job.json`},
	}
}

// queryRow is one schtasks /Query /FO CSV /NH /V line whose Last Result is last.
func queryRow(name, last string) []byte {
	return []byte(`"HOST","\` + name + `","N/A","x","Interactive only","N/A","` + last + `","HOST\alice","x"` + "\r\n")
}

const lastRunning = "267009"

// decodeXML decodes task XML text into v; the declared UTF-16 encoding is accepted because
// the text is already decoded.
func decodeXML(t *testing.T, text string, v any) {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(text))
	d.CharsetReader = func(label string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := d.Decode(v); err != nil {
		t.Fatalf("task XML does not parse: %v\n%s", err, text)
	}
}

func TestF05_C_onDemandTaskXMLGolden(t *testing.T) {
	spec := supervisorSpec()
	spec.Args = append(spec.Args, `a"b <c>&d %x%`)
	text, err := windows.OnDemandTaskXML(spec, userID)
	if err != nil {
		t.Fatalf("OnDemandTaskXML: %v", err)
	}
	if again, _ := windows.OnDemandTaskXML(spec, userID); again != text {
		t.Error("OnDemandTaskXML is not a pure function")
	}
	doc := parseTask(t, text)
	if doc.XMLName.Space != taskNS || doc.XMLName.Local != "Task" {
		t.Fatalf("root element = {%s}%s, want {%s}Task", doc.XMLName.Space, doc.XMLName.Local, taskNS)
	}

	// On demand only: no trigger of any kind.
	if strings.Contains(text, "Trigger") || len(doc.Triggers.Any) != 0 {
		t.Errorf("the on-demand task has a trigger:\n%s", text)
	}

	// The same principal as the daemon task: the user's interactive token, never elevated.
	daemon := taskXML(t, taskSpec())
	p := doc.Principals.Principal
	if !slices.Equal(p, daemon.Principals.Principal) {
		t.Errorf("principals = %+v, want the daemon task's %+v", p, daemon.Principals.Principal)
	}
	if len(p) != 1 || p[0].UserID != userID || p[0].LogonType != "InteractiveToken" || p[0].RunLevel != "LeastPrivilege" {
		t.Fatalf("principals = %+v, want one for %q with InteractiveToken and LeastPrivilege", p, userID)
	}
	if doc.Actions.Context != "" && doc.Actions.Context != p[0].ID {
		t.Errorf("Actions Context = %q does not name the principal %q", doc.Actions.Context, p[0].ID)
	}

	var extra struct {
		Settings struct {
			MultipleInstancesPolicy string `xml:"MultipleInstancesPolicy"`
		} `xml:"Settings"`
	}
	decodeXML(t, text, &extra)
	if got := extra.Settings.MultipleInstancesPolicy; got != "IgnoreNew" {
		t.Errorf("MultipleInstancesPolicy = %q, want IgnoreNew", got)
	}
	if got := doc.Settings.ExecutionTimeLimit; got != "PT15M" {
		t.Errorf("ExecutionTimeLimit = %q, want PT15M", got)
	}
	if got := doc.Settings.Hidden; got != "true" {
		t.Errorf("Hidden = %q, want true", got)
	}

	a := doc.Actions.Any
	if len(a) != 1 || a[0].XMLName.Local != "Exec" {
		t.Fatalf("actions = %+v, want exactly one Exec", a)
	}
	if want := `"` + spec.Program + `"`; a[0].Command != want {
		t.Errorf("Exec Command = %q, want the quoted program %q", a[0].Command, want)
	}
	want := `update-supervise "C:\Users\alice\AppData\Local\state dir\run\update-job.json" "a\"b <c>&d %x%"`
	if a[0].Arguments != want {
		t.Errorf("Exec Arguments = %q, want %q (Windows command-line quoting)", a[0].Arguments, want)
	}

	rel := supervisorSpec()
	rel.Program = brand.DaemonBinary + ".exe"
	quote := supervisorSpec()
	quote.Program = `C:\a"b\` + brand.DaemonBinary + ".exe"
	ctlProg := supervisorSpec()
	ctlProg.Program = "C:\\a\nb\\" + brand.DaemonBinary + ".exe"
	ctlArg := supervisorSpec()
	ctlArg.Args = []string{"update-supervise", "C:\\run\\update-job.json\x00"}
	for name, c := range map[string]struct {
		spec platform.DetachSpec
		user string
	}{
		"relative program":          {rel, userID},
		"quote in program":          {quote, userID},
		"control char in program":   {ctlProg, userID},
		"control char in argument":  {ctlArg, userID},
		"empty user":                {supervisorSpec(), ""},
		"control char in user name": {supervisorSpec(), "HOST\\al\nice"},
	} {
		if text, err := windows.OnDemandTaskXML(c.spec, c.user); err == nil {
			t.Errorf("%s: OnDemandTaskXML returned no error:\n%s", name, text)
		}
	}
}

// detachManager returns a manager whose helper task answers /Query with helperQuery; every
// other command succeeds. The raw bytes of every /XML file are kept.
func detachManager(t *testing.T, helperQuery func() ([]byte, int, error)) (*windows.ServiceManager, *fakeRun, string, *[][]byte) {
	t.Helper()
	tmp := t.TempDir()
	var raw [][]byte
	f := &fakeRun{}
	f.reply = func(c call) ([]byte, int, error) {
		if c.XMLPath != "" {
			b, err := os.ReadFile(c.XMLPath)
			if err != nil {
				t.Errorf("/XML file %s unreadable at /Create: %v", c.XMLPath, err)
			}
			raw = append(raw, b)
			if runtime.GOOS != "windows" {
				if st, err := os.Stat(c.XMLPath); err == nil && st.Mode().Perm() != 0o600 {
					t.Errorf("/XML file mode = %v, want 0600", st.Mode().Perm())
				}
			}
		}
		if tn, _ := c.value("/TN"); c.verb() == "query" && tn == helperTask() {
			return helperQuery()
		}
		return nil, 0, nil
	}
	m := windows.NewServiceManager(windows.Config{UserID: userID, TempDir: tmp, Run: f.run(t), Sleep: func(time.Duration) {}})
	return m, f, tmp, &raw
}

func TestF05_C_windowsStartDetachedCreatesThenRuns(t *testing.T) {
	spec := supervisorSpec()
	want, err := windows.OnDemandTaskXML(spec, userID)
	if err != nil {
		t.Fatalf("OnDemandTaskXML: %v", err)
	}
	for name, q := range map[string]func() ([]byte, int, error){
		"helper not installed": func() ([]byte, int, error) {
			return []byte("ERROR: The system cannot find the file specified."), 1, nil
		},
		"helper installed, not running": func() ([]byte, int, error) { return queryRow(helperTask(), "0"), 0, nil },
	} {
		m, f, tmp, raw := detachManager(t, q)
		if err := m.StartDetached(spec); err != nil {
			t.Errorf("%s: StartDetached: %v", name, err)
			continue
		}
		verbs := f.verbs(t)
		i := 0
		for i < len(verbs) && verbs[i] == "query" {
			i++
		}
		if i == 0 || !slices.Equal(verbs[i:], []string{"create", "run"}) {
			t.Errorf("%s: StartDetached ran %v, want the status query, then /Create, then /Run (never /End)", name, verbs)
			continue
		}
		calls := f.all()
		queried := false
		for _, c := range calls[:i] {
			if tn, _ := c.value("/TN"); tn == helperTask() {
				queried = true
			}
		}
		if !queried {
			t.Errorf("%s: no status query of the helper task %q: %v", name, helperTask(), calls)
		}
		create, run := calls[i], calls[i+1]
		if tn, _ := create.value("/TN"); tn != helperTask() {
			t.Errorf("%s: /Create /TN = %q, want %q", name, tn, helperTask())
		}
		if !create.has("/F") {
			t.Errorf("%s: /Create without /F prompts when the task exists", name)
		}
		if strings.TrimPrefix(create.XMLFile, "\uFEFF") != want {
			t.Errorf("%s: the /XML file is not OnDemandTaskXML(spec, user):\n%s", name, create.XMLFile)
		}
		if len(*raw) != 1 || !bytes.HasPrefix((*raw)[0], []byte{0xFF, 0xFE}) {
			t.Errorf("%s: the /XML file is not UTF-16LE with a byte order mark", name)
		}
		if _, err := os.Stat(create.XMLPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the XML file %s is left behind (stat err %v)", name, create.XMLPath, err)
		}
		if rel, err := filepath.Rel(tmp, create.XMLPath); err != nil || strings.HasPrefix(rel, "..") {
			t.Errorf("%s: XML written to %s, want under Config.TempDir %s", name, create.XMLPath, tmp)
		}
		if tn, _ := run.value("/TN"); tn != helperTask() {
			t.Errorf("%s: /Run /TN = %q, want %q", name, tn, helperTask())
		}
	}

	m, f, tmp, _ := detachManager(t, func() ([]byte, int, error) { return queryRow(helperTask(), lastRunning), 0, nil })
	if err := m.StartDetached(spec); err == nil {
		t.Error("StartDetached returned no error although the helper task is running")
	}
	for _, v := range f.verbs(t) {
		if v != "query" {
			t.Errorf("StartDetached with a running helper ran schtasks /%s", v)
		}
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("files left in TempDir: %v", left)
	}

	m, f, _, _ = detachManager(t, func() ([]byte, int, error) { return nil, 1, nil })
	bad := supervisorSpec()
	bad.Program = brand.DaemonBinary + ".exe"
	if err := m.StartDetached(bad); err == nil {
		t.Error("StartDetached accepted a relative program")
	}
	for _, v := range f.verbs(t) {
		if v != "query" {
			t.Errorf("StartDetached of a relative program ran schtasks /%s", v)
		}
	}
}

// restartManager returns a manager over an installed, running daemon task whose Status
// reports running for the first runningAfterEnd queries after /End (all of them when
// negative), then afterEnd. Sleeps are recorded, never slept.
func restartManager(t *testing.T, runningAfterEnd int, afterEnd func() ([]byte, int, error)) (*windows.ServiceManager, *fakeRun, *[]time.Duration) {
	t.Helper()
	ended, polls := false, 0
	f := &fakeRun{}
	f.reply = func(c call) ([]byte, int, error) {
		switch c.verb() {
		case "end":
			ended = true
		case "query":
			tn, _ := c.value("/TN")
			if !ended {
				return queryRow(tn, lastRunning), 0, nil
			}
			polls++
			if runningAfterEnd < 0 || polls <= runningAfterEnd {
				return queryRow(tn, lastRunning), 0, nil
			}
			return afterEnd()
		}
		return nil, 0, nil
	}
	var sleeps []time.Duration
	m := windows.NewServiceManager(windows.Config{UserID: userID, TempDir: t.TempDir(), Run: f.run(t),
		Sleep: func(d time.Duration) { sleeps = append(sleeps, d) }})
	return m, f, &sleeps
}

func checkSteps(t *testing.T, what string, sleeps []time.Duration) {
	t.Helper()
	for _, d := range sleeps {
		if d != 200*time.Millisecond {
			t.Errorf("%s: slept %v, want 200 ms steps", what, d)
			return
		}
	}
}

func TestF05_C_windowsRestartWaitsUntilTheTaskHasEnded(t *testing.T) {
	name := brand.ScheduledTaskName
	stopped := func() ([]byte, int, error) { return queryRow(name, "0"), 0, nil }

	m, f, sleeps := restartManager(t, 3, stopped)
	if err := m.Restart(name); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	verbs := f.verbs(t)
	end, run := slices.Index(verbs, "end"), slices.Index(verbs, "run")
	if end < 0 || run < 0 || run < end {
		t.Fatalf("Restart ran %v, want /End, the Status polls, then /Run", verbs)
	}
	polls := 0
	for _, v := range verbs[end+1 : run] {
		if v == "query" {
			polls++
		}
	}
	if polls < 4 {
		t.Errorf("Restart ran /Run after %d Status polls, want it only after the 4th (3 running, then not running): %v", polls, verbs)
	}
	if n := strings.Count(strings.Join(verbs, " "), "run"); n != 1 {
		t.Errorf("Restart ran /Run %d times, want once: %v", n, verbs)
	}
	if n := len(*sleeps); n < 3 || n > 4 {
		t.Errorf("Restart slept %d times through Config.Sleep, want one 200 ms step per running poll", n)
	}
	checkSteps(t, "3 running polls", *sleeps)

	m, f, sleeps = restartManager(t, -1, stopped)
	if err := m.Restart(name); err == nil {
		t.Error("Restart returned no error although the task never stopped")
	}
	if slices.Contains(f.verbs(t), "run") {
		t.Errorf("Restart ran /Run although the task never stopped: %v", f.verbs(t))
	}
	var total time.Duration
	for _, d := range *sleeps {
		total += d
	}
	if total < 9800*time.Millisecond || total > 10200*time.Millisecond {
		t.Errorf("Restart waited %v in %d steps through Config.Sleep, want the 10 s bound", total, len(*sleeps))
	}
	checkSteps(t, "never stops", *sleeps)

	for what, after := range map[string]func() ([]byte, int, error){
		"unparseable status": func() ([]byte, int, error) { return nil, 0, nil },
		"status error":       func() ([]byte, int, error) { return nil, -1, errors.New("schtasks: access denied") },
		"not installed":      func() ([]byte, int, error) { return nil, 1, nil },
	} {
		m, f, sleeps := restartManager(t, 0, after)
		if err := m.Restart(name); err != nil {
			t.Errorf("%s: Restart: %v", what, err)
		}
		verbs := f.verbs(t)
		if end, run := slices.Index(verbs, "end"), slices.Index(verbs, "run"); end < 0 || run < end {
			t.Errorf("%s: Restart ran %v, want /End then /Run", what, verbs)
		}
		if len(*sleeps) > 1 {
			t.Errorf("%s: Restart kept waiting (%d sleeps) instead of proceeding to /Run", what, len(*sleeps))
		}
	}
}

func TestF05_C_windowsUninstallDeletesTheHelperTaskFirst(t *testing.T) {
	name := brand.ScheduledTaskName
	deletes := func(f *fakeRun) []string {
		var tns []string
		for _, c := range f.all() {
			if c.verb() == "delete" {
				tn, _ := c.value("/TN")
				tns = append(tns, tn)
			}
		}
		return tns
	}

	m, f, _ := newManager(t, 0)
	if err := m.Uninstall(name); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if got := deletes(f); !slices.Equal(got, []string{helperTask(), name}) {
		t.Errorf("Uninstall deleted %q, want the helper task %q first, then %q", got, helperTask(), name)
	}

	for what, helper := range map[string]func(c call) ([]byte, int, error){
		"helper not installed": func(c call) ([]byte, int, error) {
			return []byte("ERROR: The system cannot find the file specified."), 1, nil
		},
		"helper delete fails": func(c call) ([]byte, int, error) {
			if c.verb() == "delete" {
				return []byte("ERROR: Access is denied."), 1, nil
			}
			return queryRow(helperTask(), "0"), 0, nil
		},
	} {
		f := &fakeRun{reply: func(c call) ([]byte, int, error) {
			if tn, _ := c.value("/TN"); tn == helperTask() {
				return helper(c)
			}
			return nil, 0, nil
		}}
		m := windows.NewServiceManager(windows.Config{UserID: userID, TempDir: t.TempDir(), Run: f.run(t)})
		if err := m.Uninstall(name); err != nil {
			t.Errorf("%s: Uninstall: %v", what, err)
		}
		got := deletes(f)
		if len(got) == 0 || got[len(got)-1] != name || slices.Index(got, name) != len(got)-1 {
			t.Errorf("%s: Uninstall deleted %q, want the daemon task %q deleted last and once", what, got, name)
		}
	}
}
