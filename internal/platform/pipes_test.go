package platform_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// The Windows pipe names are the brand base name plus "-<user>" (CTLWIN: one pair per user).
// Paths takes the OS as an argument, so these exact values run on every host.
func TestF05_B_windowsPipeNamesExact(t *testing.T) {
	cases := []struct {
		name, home string
		env        map[string]string
		suffix     string
		appData    string
	}{
		{"USERNAME", `C:\Users\alice`, map[string]string{"USERNAME": "alice"}, "-alice", `C:\Users\alice\AppData\Local`},
		{"user from the home directory", `C:\Users\bob`, map[string]string{}, "-bob", `C:\Users\bob\AppData\Local`},
		{"separators in the user name", `C:\Users\x`, map[string]string{"USERNAME": `DOM\carol/x`}, "-DOM_carol_x", `C:\Users\x\AppData\Local`},
		{"no user at all", "", map[string]string{}, "", `\AppData\Local`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := platform.Paths("windows", envOf(c.env), c.home)
			if want := brand.CtlPipe + c.suffix; got.Ctl != want {
				t.Errorf("Ctl = %q, want %q", got.Ctl, want)
			}
			if want := brand.HookPipe + c.suffix; got.Hook != want {
				t.Errorf("Hook = %q, want %q", got.Hook, want)
			}
			if want := c.appData + `\` + brand.DataDir; got.Data != want {
				t.Errorf("Data = %q, want %q (LOCALAPPDATA unset falls back to <home>\\AppData\\Local)", got.Data, want)
			}
		})
	}
}
