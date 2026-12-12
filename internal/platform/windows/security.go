package windows

import (
	"fmt"
	"regexp"

	"github.com/shipafk/shipafk/internal/platform"
)

// userSID admits account SIDs only: local and domain accounts (S-1-5-21-...) and Microsoft
// Entra ID accounts (S-1-12-1-...). Well-known groups such as Everyone (S-1-1-0),
// Authenticated Users (S-1-5-11) or BUILTIN\Users (S-1-5-32-545) never match.
var userSID = regexp.MustCompile(`^S-1-(5-21|12-1)(-[0-9]{1,10}){1,14}$`)

// PipeSDDL returns the owner-only security descriptor of a named pipe for the user sid
// (CTLWIN): sid owns the pipe and is the only entry of a protected DACL, so nothing is
// inherited and no other account, group or remote caller gets any access.
func PipeSDDL(sid string) (string, error) {
	if !userSID.MatchString(sid) {
		return "", fmt.Errorf("windows platform: %q is not a user account SID", sid)
	}
	return "O:" + sid + "D:P(A;;GA;;;" + sid + ")", nil
}

// CheckNotElevated refuses an elevated (Administrator) process unless force is set.
func CheckNotElevated(elevated, force bool) error {
	if elevated && !force {
		return fmt.Errorf("%w: the process runs elevated as Administrator; run it as a normal user, or pass --force-root", platform.ErrRunAsRoot)
	}
	return nil
}
