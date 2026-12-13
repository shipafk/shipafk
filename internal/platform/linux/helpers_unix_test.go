//go:build !windows

package linux_test

import "strings"

// Test helpers used only by the Unix-only tests, kept out of the untagged helpers file so
// that staticcheck for GOOS=windows does not report them unused.

// userCtl reports whether c is "systemctl --user <verb> [<unit>]" (other flags such as
// --no-pager are allowed) and returns the verb and the unit ("" when absent).
func (c call) userCtl() (verb, unit string, ok bool) {
	if c.Name != "systemctl" || len(c.Args) == 0 || c.Args[0] != "--user" {
		return "", "", false
	}
	var pos []string
	for _, a := range c.Args[1:] {
		if !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
		}
	}
	switch len(pos) {
	case 1:
		return pos[0], "", true
	case 2:
		return pos[0], pos[1], true
	}
	return "", "", false
}

func (f *fakeRun) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

// with returns the "systemctl --user <verb>" calls.
func (f *fakeRun) with(verb string) []call {
	var out []call
	for _, c := range f.got() {
		if v, _, ok := c.userCtl(); ok && v == verb {
			out = append(out, c)
		}
	}
	return out
}

// named returns the calls to the command name.
func (f *fakeRun) named(name string) []call {
	var out []call
	for _, c := range f.got() {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}
