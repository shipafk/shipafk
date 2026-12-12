package linux_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/platform/linux"
)

func TestF05_A1_lingerCommandThroughInjectedRunnerPrintsExactSudoOnFailure(t *testing.T) {
	t.Run("success runs loginctl once as an argument list", func(t *testing.T) {
		f := &fakeRun{}
		if err := linux.EnableLinger(f.run, "alice"); err != nil {
			t.Fatalf("EnableLinger: %v", err)
		}
		calls := f.got()
		if len(calls) != 1 || calls[0].Name != "loginctl" || !slices.Equal(calls[0].Args, []string{"enable-linger", "alice"}) {
			t.Errorf("calls = %v, want exactly [loginctl enable-linger alice]", calls)
		}
	})
	const sudo = "sudo loginctl enable-linger alice"
	failures := map[string]func(call) ([]byte, int, error){
		"polkit denies": func(call) ([]byte, int, error) { return []byte("Access denied"), 1, nil },
		"cannot run it": func(call) ([]byte, int, error) { return nil, 0, errors.New("exec: loginctl: not found") },
		"other exit":    func(call) ([]byte, int, error) { return nil, 127, nil },
		"empty failure": func(call) ([]byte, int, error) { return nil, 1, nil },
	}
	for name, reply := range failures {
		t.Run(name, func(t *testing.T) {
			f := &fakeRun{reply: reply}
			err := linux.EnableLinger(f.run, "alice")
			if err == nil {
				t.Fatal("EnableLinger succeeded although loginctl failed")
			}
			if !strings.Contains(err.Error(), sudo) {
				t.Errorf("error %q does not hold the exact command %q", err, sudo)
			}
		})
	}
}

func TestF05_A1_lingerRefusesUnsafeUserNamesWithoutRunningAnything(t *testing.T) {
	for _, user := range []string{"", "-r", "--help", "a b", "bob;rm -rf ~", "$(id)", "x\ny", "a/b", "`id`", "a|b"} {
		f := &fakeRun{}
		err := linux.EnableLinger(f.run, user)
		if err == nil {
			t.Errorf("EnableLinger(%q) succeeded", user)
		}
		if n := len(f.got()); n != 0 {
			t.Errorf("EnableLinger(%q) ran %d commands, want none", user, n)
		}
	}
	for _, user := range []string{"alice", "first.last", "svc_user-1", "Bob"} {
		f := &fakeRun{}
		if err := linux.EnableLinger(f.run, user); err != nil {
			t.Errorf("EnableLinger(%q): %v", user, err)
		}
	}
}
