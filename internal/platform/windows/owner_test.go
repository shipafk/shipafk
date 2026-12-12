package windows_test

import (
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/platform/windows"
)

// The pipe owner is set explicitly to the user: left out, an elevated token's default owner
// (BUILTIN\Administrators) would own the pipe and could rewrite its DACL.
func TestF05_A1_pipeSddlOwnerIsTheUser(t *testing.T) {
	sddl, err := windows.PipeSDDL(userSID)
	if err != nil {
		t.Fatalf("PipeSDDL: %v", err)
	}
	owner, _, ok := strings.Cut(strings.TrimPrefix(sddl, "O:"), "D:")
	if !strings.HasPrefix(sddl, "O:") || !ok || !sidRe.MatchString(owner) || owner != userSID {
		t.Errorf("SDDL %q: owner is not the user %s", sddl, userSID)
	}
}
