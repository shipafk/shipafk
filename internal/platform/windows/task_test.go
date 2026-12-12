package windows_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/windows"
)

// The task XML is generated at run time and checked by parsing it, so no golden file holds a
// product name. Q-13: a logon Scheduled Task only; Task Scheduler cannot restart within the
// 5 s of SPEC 8.4, so restart-on-failure uses its 1 minute minimum (recorded deviation).

func taskXML(t *testing.T, spec platform.ServiceSpec) taskDoc {
	t.Helper()
	text, err := windows.TaskXML(spec, userID)
	if err != nil {
		t.Fatalf("TaskXML: %v", err)
	}
	return parseTask(t, text)
}

func TestF05_A1_taskXmlTextBuiltAtRunTime(t *testing.T) {
	doc := taskXML(t, taskSpec("--flag"))
	if doc.XMLName.Space != taskNS || doc.XMLName.Local != "Task" {
		t.Fatalf("root element = {%s}%s, want {%s}Task", doc.XMLName.Space, doc.XMLName.Local, taskNS)
	}
	if !slices.Contains([]string{"1.2", "1.3", "1.4"}, doc.Version) {
		t.Errorf("Task version = %q, want 1.2 or later (RestartOnFailure needs it)", doc.Version)
	}

	// Logon trigger of the current user, and nothing else: no boot, time or idle trigger.
	trig := doc.Triggers.Any
	if len(trig) != 1 || trig[0].XMLName.Local != "LogonTrigger" {
		names := []string{}
		for _, x := range trig {
			names = append(names, x.XMLName.Local)
		}
		t.Fatalf("triggers = %v, want exactly one LogonTrigger", names)
	}
	if e := trig[0].Enabled; e != "" && e != "true" {
		t.Errorf("LogonTrigger Enabled = %q, want true", e)
	}
	if trig[0].UserID != userID {
		t.Errorf("LogonTrigger UserId = %q, want the current user %q (not any user's logon)", trig[0].UserID, userID)
	}

	// Runs as the user, interactive token (no stored password), never elevated: an elevated
	// daemon refuses to start.
	p := doc.Principals.Principal
	if len(p) != 1 {
		t.Fatalf("%d principals, want 1", len(p))
	}
	if p[0].UserID != userID {
		t.Errorf("Principal UserId = %q, want %q", p[0].UserID, userID)
	}
	if p[0].LogonType != "InteractiveToken" {
		t.Errorf("Principal LogonType = %q, want InteractiveToken (per-user, no password)", p[0].LogonType)
	}
	if rl := p[0].RunLevel; rl != "" && rl != "LeastPrivilege" {
		t.Errorf("Principal RunLevel = %q, want LeastPrivilege", rl)
	}
	if doc.Actions.Context != "" && doc.Actions.Context != p[0].ID {
		t.Errorf("Actions Context = %q does not name the principal %q", doc.Actions.Context, p[0].ID)
	}

	s := doc.Settings
	if s.ExecutionTimeLimit != "PT0S" {
		t.Errorf("ExecutionTimeLimit = %q, want PT0S (the default stops the daemon after 72 h)", s.ExecutionTimeLimit)
	}
	if s.DisallowStartIfOnBatteries != "false" {
		t.Errorf("DisallowStartIfOnBatteries = %q, want false (the default is true)", s.DisallowStartIfOnBatteries)
	}
	if s.StopIfGoingOnBatteries != "false" {
		t.Errorf("StopIfGoingOnBatteries = %q, want false (the default is true)", s.StopIfGoingOnBatteries)
	}
	if s.Hidden != "true" {
		t.Errorf("Hidden = %q, want true", s.Hidden)
	}
	if s.Enabled != "" && s.Enabled != "true" {
		t.Errorf("Settings Enabled = %q, want true", s.Enabled)
	}
	r := s.RestartOnFailure
	if r == nil {
		t.Fatal("no RestartOnFailure: a crashed daemon would stay down until the next logon")
	}
	if r.Interval != "PT1M" {
		t.Errorf("RestartOnFailure Interval = %q, want PT1M (the shortest Task Scheduler allows)", r.Interval)
	}
	if n, err := strconv.Atoi(r.Count); err != nil || n < 1 {
		t.Errorf("RestartOnFailure Count = %q, want a positive number", r.Count)
	}

	a := doc.Actions.Any
	if len(a) != 1 || a[0].XMLName.Local != "Exec" {
		t.Fatalf("actions = %d, want exactly one Exec", len(a))
	}
	if cmd := a[0].Command; cmd != daemonExe() && cmd != `"`+daemonExe()+`"` {
		t.Errorf("Exec Command = %q, want %q", cmd, daemonExe())
	}
	if a[0].Arguments != "--flag" {
		t.Errorf("Exec Arguments = %q, want %q", a[0].Arguments, "--flag")
	}
}

func TestF05_A1_taskXmlQuotesArgumentsAndEscapesXml(t *testing.T) {
	spec := taskSpec("--flag", "a b")
	spec.Program = `C:\Users\A&B<x>\` + brand.DaemonBinary + ".exe"
	a := taskXML(t, spec).Actions.Any
	if len(a) != 1 {
		t.Fatalf("actions = %d, want 1", len(a))
	}
	if cmd := a[0].Command; cmd != spec.Program && cmd != `"`+spec.Program+`"` {
		t.Errorf("Exec Command = %q, want %q after XML unescaping", cmd, spec.Program)
	}
	if want := `--flag "a b"`; a[0].Arguments != want {
		t.Errorf("Exec Arguments = %q, want %q (Windows command-line quoting)", a[0].Arguments, want)
	}
}

func TestF05_A1_taskXmlRefusesBadInput(t *testing.T) {
	rel := taskSpec()
	rel.Program = brand.DaemonBinary + ".exe"
	ctl := taskSpec("a\x00b")
	cases := map[string]struct {
		spec platform.ServiceSpec
		user string
	}{
		"relative program":    {rel, userID},
		"empty user":          {taskSpec(), ""},
		"control char in arg": {ctl, userID},
	}
	for name, c := range cases {
		if text, err := windows.TaskXML(c.spec, c.user); err == nil {
			t.Errorf("%s: TaskXML returned no error:\n%s", name, text)
		}
	}
}

// newManager returns a manager over a fake runner; queryCode is the exit status of
// "schtasks /Query" (0: the task exists, 1: it does not).
func newManager(t *testing.T, queryCode int) (*windows.ServiceManager, *fakeRun, string) {
	tmp := t.TempDir()
	f := &fakeRun{reply: func(c call) ([]byte, int, error) {
		if c.verb() == "query" {
			return nil, queryCode, nil
		}
		return nil, 0, nil
	}}
	m := windows.NewServiceManager(windows.Config{UserID: userID, TempDir: tmp, Run: f.run(t)})
	return m, f, tmp
}

func TestF05_A1_installRegistersLogonTaskThroughInjectedSchtasks(t *testing.T) {
	m, f, tmp := newManager(t, 1)
	spec := taskSpec("--flag")
	if err := m.Install(spec); err != nil {
		t.Fatalf("Install: %v", err)
	}
	var create *call
	for _, c := range f.all() {
		if !c.isSchtasks() {
			t.Errorf("Install ran %q: only schtasks.exe may be run", c)
		}
		if c.verb() == "create" {
			cc := c
			create = &cc
		}
	}
	if create == nil {
		t.Fatalf("Install ran no schtasks /Create: %v", f.all())
	}
	if tn, _ := create.value("/TN"); tn != brand.ScheduledTaskName {
		t.Errorf("/TN = %q, want %q", tn, brand.ScheduledTaskName)
	}
	if !create.has("/F") {
		t.Error("/Create without /F prompts when the task exists, so a reinstall would hang")
	}
	if create.XMLPath == "" || create.XMLFile == "" {
		t.Fatalf("/Create got no readable /XML file: %q", create)
	}
	want, err := windows.TaskXML(spec, userID)
	if err != nil {
		t.Fatalf("TaskXML: %v", err)
	}
	if strings.TrimPrefix(create.XMLFile, "\uFEFF") != want {
		t.Errorf("the /XML file is not TaskXML(spec, user):\n%s", create.XMLFile)
	}
	if _, err := os.Stat(create.XMLPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the task XML file %s is left behind after Install (stat err %v)", create.XMLPath, err)
	}
	if rel, err := filepath.Rel(tmp, create.XMLPath); err != nil || strings.HasPrefix(rel, "..") {
		t.Errorf("task XML written to %s, want under Config.TempDir %s", create.XMLPath, tmp)
	}
}

func TestF05_A1_installFailureIsAnErrorAndLeavesNoFile(t *testing.T) {
	tmp := t.TempDir()
	f := &fakeRun{reply: func(c call) ([]byte, int, error) {
		if c.verb() == "create" {
			return []byte("ERROR: Access is denied."), 1, nil
		}
		return nil, 1, nil
	}}
	m := windows.NewServiceManager(windows.Config{UserID: userID, TempDir: tmp, Run: f.run(t)})
	if err := m.Install(taskSpec()); err == nil {
		t.Fatal("Install returned no error although schtasks /Create failed")
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("files left in TempDir after a failed Install: %v", left)
	}
}

func TestF05_A1_lifecycleMapsToSchtasksVerbs(t *testing.T) {
	name := brand.ScheduledTaskName
	cases := []struct {
		op   string
		do   func(m *windows.ServiceManager) error
		want string // the verb that must be run, after any /Query
	}{
		{"start", func(m *windows.ServiceManager) error { return m.Start(name) }, "run"},
		{"stop", func(m *windows.ServiceManager) error { return m.Stop(name) }, "end"},
		{"uninstall", func(m *windows.ServiceManager) error { return m.Uninstall(name) }, "delete"},
	}
	for _, c := range cases {
		m, f, _ := newManager(t, 0)
		if err := c.do(m); err != nil {
			t.Errorf("%s: %v", c.op, err)
			continue
		}
		var found *call
		for _, x := range f.all() {
			if x.verb() == c.want {
				xx := x
				found = &xx
			}
		}
		if found == nil {
			t.Errorf("%s ran %v, want schtasks /%s", c.op, f.verbs(t), c.want)
			continue
		}
		if tn, _ := found.value("/TN"); tn != name {
			t.Errorf("%s: /TN = %q, want %q", c.op, tn, name)
		}
		if c.want == "delete" && !found.has("/F") {
			t.Error("uninstall: /Delete without /F prompts for confirmation and would hang")
		}
	}

	m, f, _ := newManager(t, 0)
	if err := m.Restart(name); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	var seq []string
	for _, v := range f.verbs(t) {
		if v == "end" || v == "run" {
			seq = append(seq, v)
		}
	}
	if !slices.Equal(seq, []string{"end", "run"}) {
		t.Errorf("Restart ran %v, want /End then /Run", f.verbs(t))
	}
}

func TestF05_A1_notInstalledTaskIsErrNotInstalled(t *testing.T) {
	name := brand.ScheduledTaskName
	ops := map[string]func(m *windows.ServiceManager) error{
		"uninstall": func(m *windows.ServiceManager) error { return m.Uninstall(name) },
		"start":     func(m *windows.ServiceManager) error { return m.Start(name) },
		"stop":      func(m *windows.ServiceManager) error { return m.Stop(name) },
		"restart":   func(m *windows.ServiceManager) error { return m.Restart(name) },
	}
	for op, do := range ops {
		m, f, _ := newManager(t, 1)
		if err := do(m); !errors.Is(err, platform.ErrNotInstalled) {
			t.Errorf("%s of a missing task: err = %v, want ErrNotInstalled", op, err)
		}
		for _, v := range f.verbs(t) {
			if v != "query" {
				t.Errorf("%s of a missing task ran schtasks /%s", op, v)
			}
		}
	}
	m, _, _ := newManager(t, 1)
	st, err := m.Status(name)
	if err != nil || st.Installed || st.Running {
		t.Errorf("Status of a missing task = %+v, %v; want not installed, not running, no error", st, err)
	}
}

func TestF05_A1_badTaskNameRunsNothing(t *testing.T) {
	for _, name := range []string{"", "/F", "-x", `a"b`, "a\nb"} {
		m, f, _ := newManager(t, 0)
		spec := taskSpec()
		spec.Name = name
		errs := []error{m.Install(spec), m.Uninstall(name), m.Start(name), m.Stop(name), m.Restart(name)}
		if _, err := m.Status(name); err == nil {
			t.Errorf("Status(%q) accepted a task name schtasks would misparse", name)
		}
		for i, err := range errs {
			if err == nil {
				t.Errorf("operation %d accepted the task name %q", i, name)
			}
		}
		if c := f.all(); len(c) != 0 {
			t.Errorf("task name %q reached schtasks: %v", name, c)
		}
	}
}
