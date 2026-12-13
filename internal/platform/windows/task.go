// Package windows is the Windows platform (F-05): the logon Scheduled Task, the DPAPI master
// key, the owner-only named pipe and the elevation check. The files without a _windows suffix
// are pure and build and run on every host; system calls live in _windows.go files only.
package windows

import (
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/shipafk/shipafk/internal/platform"
)

// Runner runs one command given as an argument list, never a shell string. It returns the
// combined output and the exit status; a non-nil error means the command could not be run.
type Runner func(name string, args ...string) (output []byte, code int, err error)

// Config is everything the service manager takes from the machine, injectable for tests.
type Config struct {
	UserID  string // the current user (DOMAIN\user or SID): logon trigger and task principal
	TempDir string // where Install writes the task XML handed to schtasks /XML; empty: os.TempDir()
	Run     Runner
	Sleep   func(time.Duration) // between the Status polls of Restart; nil: time.Sleep
}

// ServiceManager is the logon Scheduled Task service manager (schtasks.exe through Run).
// Q-13: a Scheduled Task only; its restart-on-failure cannot meet the 5 s of SPEC 8.4.
type ServiceManager struct{ c Config }

var _ platform.ServiceManager = (*ServiceManager)(nil)

// NewServiceManager returns a manager that works through c.
func NewServiceManager(c Config) *ServiceManager { return &ServiceManager{c: c} }

const schtasks = "schtasks.exe"

// taskRunning is SCHED_S_TASK_RUNNING (0x41301), the "Last Result" schtasks reports while an
// instance runs. It is a number, so it reads the same in every display language.
const taskRunning = "267009"

// taskName admits names schtasks cannot mistake for a switch or split.
var taskName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func checkName(name string) error {
	if !taskName.MatchString(name) {
		return fmt.Errorf("windows platform: %q is not a valid task name", name)
	}
	return nil
}

// Install writes the task XML to a temporary UTF-16 file and registers it with
// "schtasks /Create /XML"; /F replaces an existing task. The file is always removed.
func (m *ServiceManager) Install(spec platform.ServiceSpec) error {
	if err := checkName(spec.Name); err != nil {
		return err
	}
	text, err := TaskXML(spec, m.c.UserID)
	if err != nil {
		return err
	}
	return m.create(spec.Name, text)
}

// create writes text to a temporary owner-only UTF-16 file and registers it as the task name
// with "schtasks /Create /XML"; /F replaces an existing task. The file is always removed.
func (m *ServiceManager) create(name, text string) error {
	dir := m.c.TempDir
	if dir == "" {
		dir = os.TempDir()
	}
	f, err := os.CreateTemp(dir, "task-*.xml")
	if err != nil {
		return fmt.Errorf("windows platform: task XML file: %w", err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(utf16File(text))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("windows platform: write task XML: %w", err)
	}
	return m.do("/Create", "/TN", name, "/XML", f.Name(), "/F")
}

// Uninstall deletes the update helper task first, best effort, so a leftover helper cannot
// outlive the uninstall; then it ends the running instance, if any, and deletes the task.
func (m *ServiceManager) Uninstall(name string) error {
	if err := m.require(name); err != nil {
		return err
	}
	_, _, _ = m.c.Run(schtasks, "/Delete", "/TN", platform.UpdateHelperName("windows"), "/F") // usually not installed
	if err := m.end(name); err != nil {
		return err
	}
	return m.do("/Delete", "/TN", name, "/F")
}

// Start runs the task now.
func (m *ServiceManager) Start(name string) error {
	if err := m.require(name); err != nil {
		return err
	}
	return m.do("/Run", "/TN", name)
}

// Stop ends the running instance; a task that is not running is not an error.
func (m *ServiceManager) Stop(name string) error {
	if err := m.require(name); err != nil {
		return err
	}
	return m.end(name)
}

// Restart ends the running instance, waits until it has ended, then runs the task: with
// MultipleInstancesPolicy IgnoreNew a /Run while the old instance is still ending is ignored
// without an error. The wait stops at once when Status fails or reports no running instance;
// an instance still running after 10 s is an error and the task is not run.
func (m *ServiceManager) Restart(name string) error {
	if err := m.require(name); err != nil {
		return err
	}
	if err := m.end(name); err != nil {
		return err
	}
	sleep := m.c.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	const step, bound = 200 * time.Millisecond, 10 * time.Second
	for waited := time.Duration(0); ; waited += step {
		if st, err := m.Status(name); err != nil || !st.Running {
			break
		}
		if waited >= bound {
			return fmt.Errorf("windows platform: %s still runs %v after schtasks /End", name, bound)
		}
		sleep(step)
	}
	return m.do("/Run", "/TN", name)
}

// Status reports whether the task exists and whether an instance runs. A task schtasks
// cannot find is not installed and not an error.
func (m *ServiceManager) Status(name string) (platform.ServiceStatus, error) {
	if err := checkName(name); err != nil {
		return platform.ServiceStatus{}, err
	}
	out, ok, err := m.query(name)
	if err != nil || !ok {
		return platform.ServiceStatus{}, err
	}
	rec, err := csv.NewReader(strings.NewReader(string(out))).Read()
	if err != nil || len(rec) < 7 {
		return platform.ServiceStatus{}, fmt.Errorf("windows platform: schtasks /Query gave no task state for %s", name)
	}
	// Column 7 of the verbose CSV list is "Last Result".
	return platform.ServiceStatus{Installed: true, Running: strings.TrimSpace(rec[6]) == taskRunning}, nil
}

// query runs the verbose CSV query; a non-zero exit means schtasks has no such task.
func (m *ServiceManager) query(name string) ([]byte, bool, error) {
	out, code, err := m.c.Run(schtasks, "/Query", "/TN", name, "/FO", "CSV", "/NH", "/V")
	if err != nil {
		return nil, false, fmt.Errorf("windows platform: schtasks /Query: %w", err)
	}
	return out, code == 0, nil
}

// require fails with ErrNotInstalled unless the task exists.
func (m *ServiceManager) require(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	_, ok, err := m.query(name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s", platform.ErrNotInstalled, name)
	}
	return nil
}

// end runs "schtasks /End". schtasks fails when no instance runs, so a failure is accepted
// only when the task is then reported as not running.
func (m *ServiceManager) end(name string) error {
	out, code, err := m.c.Run(schtasks, "/End", "/TN", name)
	if err == nil && code == 0 {
		return nil
	}
	if st, serr := m.Status(name); serr == nil && !st.Running {
		return nil
	}
	return fmt.Errorf("windows platform: schtasks /End: %s", detail(out, code, err))
}

// do runs one schtasks command and turns a failure into an error.
func (m *ServiceManager) do(args ...string) error {
	out, code, err := m.c.Run(schtasks, args...)
	if err != nil || code != 0 {
		return fmt.Errorf("windows platform: schtasks %s: %s", args[0], detail(out, code, err))
	}
	return nil
}

// detail is the short, printable reason of a failed command.
func detail(out []byte, code int, err error) string {
	if err != nil {
		return err.Error()
	}
	s := strings.TrimSpace(string(out))
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "")
	}
	if s == "" {
		return fmt.Sprintf("exit status %d", code)
	}
	return fmt.Sprintf("exit status %d: %s", code, s)
}

// utf16File is text as UTF-16LE with a byte order mark, the form schtasks /XML reads.
func utf16File(text string) []byte {
	u := utf16.Encode([]rune(text))
	b := make([]byte, 0, 2+2*len(u))
	b = append(b, 0xFF, 0xFE)
	for _, c := range u {
		b = append(b, byte(c), byte(c>>8))
	}
	return b
}

// TaskXML returns the Task Scheduler XML of the logon task that runs spec for userID: logon
// trigger of that user only, interactive token without elevation, no execution time limit,
// no battery conditions, left out of the Task Scheduler list (Hidden hides the task, not a
// console window), restarted on failure every minute (Task Scheduler's shortest interval;
// Q-13 deviation from the 5 s of SPEC 8.4).
func TaskXML(spec platform.ServiceSpec, userID string) (string, error) {
	user, command, arguments, err := execParts(spec.Program, spec.Args, userID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(taskTemplate, user, user, command, arguments), nil
}

// execParts validates the user, the program and its arguments of a task and returns them
// XML-escaped: the user, the quoted program and the Arguments element (empty without
// arguments).
func execParts(program string, argv []string, userID string) (user, command, arguments string, err error) {
	if userID == "" || hasControl(userID) {
		return "", "", "", errors.New("windows platform: task needs the current user")
	}
	if !absWindows(program) || hasControl(program) || strings.Contains(program, `"`) {
		return "", "", "", fmt.Errorf("windows platform: task program %q is not an absolute Windows path", program)
	}
	args := make([]string, len(argv))
	for i, a := range argv {
		if hasControl(a) {
			return "", "", "", fmt.Errorf("windows platform: task argument %d holds a control character", i)
		}
		args[i] = quoteArg(a)
	}
	if len(args) > 0 {
		arguments = "\n      <Arguments>" + esc(strings.Join(args, " ")) + "</Arguments>"
	}
	return esc(userID), esc(`"` + program + `"`), arguments, nil
}

const taskTemplate = `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>%s</UserId>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>%s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Hidden>true</Hidden>
    <Enabled>true</Enabled>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>999</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>%s
    </Exec>
  </Actions>
</Task>
`

func esc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s)) // a strings.Builder never fails
	return b.String()
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7F })
}

// absWindows accepts a drive path (C:\...) or a UNC path (\\server\share\...).
func absWindows(p string) bool {
	if strings.HasPrefix(p, `\\`) {
		return len(p) > 2
	}
	return len(p) > 3 && p[1] == ':' && p[2] == '\\' &&
		(p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z')
}

// quoteArg quotes one argument the way CommandLineToArgvW reads it back.
func quoteArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			slashes++
		case '"':
			for ; slashes > 0; slashes-- {
				b.WriteByte('\\')
			}
			b.WriteByte('\\')
		default:
			slashes = 0
		}
		b.WriteByte(s[i])
	}
	for ; slashes > 0; slashes-- {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}
