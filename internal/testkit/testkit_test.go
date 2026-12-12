package testkit

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// recorder is a Reporter that keeps what a failing assertion says.
type recorder struct{ msgs []string }

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
}
func (r *recorder) text() string { return strings.Join(r.msgs, "\n") }

func TestMain(m *testing.M) {
	HelperMain(m, map[string]HelperFunc{
		"echo": func(args []string) int {
			fmt.Println(strings.Join(args, " "))
			fmt.Fprintln(os.Stderr, "err:"+strings.Join(args, " "))
			return 0
		},
		"exit": func(args []string) int {
			n, _ := strconv.Atoi(args[0])
			return n
		},
		"env": func([]string) int {
			fmt.Printf("%q\n", os.Getenv(helperEnv))
			return 0
		},
		"hang": func([]string) int {
			time.Sleep(time.Hour)
			return 0
		},
		// spawn starts a "hang" child of its own, prints the child's pid, and hangs.
		"spawn": func([]string) int {
			exe, err := os.Executable()
			if err != nil {
				return 1
			}
			child := exec.Command(exe)
			child.Env = append(os.Environ(), helperEnv+"=hang")
			if err := child.Start(); err != nil {
				return 1
			}
			fmt.Println(child.Process.Pid)
			time.Sleep(time.Hour)
			return 0
		},
	})
}
