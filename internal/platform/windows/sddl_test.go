package windows_test

import (
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/platform/windows"
)

// CTLWIN: the control and hook pipes carry an owner-only ACL built from the current user's
// SID. The string builder is pure, so it is checked here on every host; the real pipe ACL is
// checked by pipe_windows_test.go on a Windows runner.

func TestF05_A1_pipeSddlIsOwnerOnlyAndProtected(t *testing.T) {
	for _, sid := range []string{userSID, "S-1-5-21-1-2-3-500", "S-1-12-1-1-2-3-4"} {
		sddl, err := windows.PipeSDDL(sid)
		if err != nil {
			t.Fatalf("PipeSDDL(%s): %v", sid, err)
		}
		flags, _ := dacl(t, sddl)
		if !strings.Contains(flags, "P") {
			t.Errorf("SDDL %q: DACL is not protected (D:P), so inherited ACEs could widen it", sddl)
		}
		own := checkOwnerOnly(t, sddl, sid)
		full := false
		for _, a := range own {
			if a.Type == "A" && (a.Rights == "GA" || a.Rights == "FA") {
				full = true
			}
		}
		if !full {
			t.Errorf("SDDL %q: the owner %s has no full-access allow ACE (GA or FA)", sddl, sid)
		}
	}
}

func TestF05_A1_pipeSddlRefusesNonUserSids(t *testing.T) {
	bad := []string{
		"",
		"WD",                   // alias, not a SID
		"S-1-1-0)(A;;GA;;;WD",  // ACE injection
		"S-1-5-21-1-2-3-1001;", // field injection
		" S-1-5-21-1-2-3-1001", // padding
		"S-1-1-0",              // Everyone
		"S-1-5-11",             // Authenticated Users
		"S-1-5-32-545",         // BUILTIN\Users
		"S-1-5-7",              // Anonymous
		"S-1-5-2",              // Network
	}
	for _, sid := range bad {
		if sddl, err := windows.PipeSDDL(sid); err == nil {
			t.Errorf("PipeSDDL(%q) = %q, want an error", sid, sddl)
		}
	}
}
