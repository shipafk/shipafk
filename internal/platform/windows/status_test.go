package windows_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform/windows"
)

// Status reads "Last Result" (column 7 of schtasks /Query /FO CSV /NH /V), which is numeric
// and so the same in every display language; 267009 is SCHED_S_TASK_RUNNING.
func TestF05_A1_statusReadsRunningFromLastResult(t *testing.T) {
	row := func(last string) string {
		return `"HOST","\` + brand.ScheduledTaskName + `","N/A","x","Interactive only","N/A","` + last + `","HOST\alice","x"` + "\r\n"
	}
	for _, c := range []struct {
		out     string
		running bool
		fails   bool
	}{{row("267009"), true, false}, {row("0"), false, false}, {row("1"), false, false}, {"", false, true}, {`"a","b"`, false, true}} {
		f := &fakeRun{reply: func(call) ([]byte, int, error) { return []byte(c.out), 0, nil }}
		m := windows.NewServiceManager(windows.Config{UserID: userID, TempDir: t.TempDir(), Run: f.run(t)})
		st, err := m.Status(brand.ScheduledTaskName)
		if c.fails {
			if err == nil {
				t.Errorf("Status over %q = %+v, want an error", c.out, st)
			}
			continue
		}
		if err != nil || !st.Installed || st.Running != c.running {
			t.Errorf("Status over %q = %+v, %v; want installed, running %v", c.out, st, err, c.running)
		}
	}
}
