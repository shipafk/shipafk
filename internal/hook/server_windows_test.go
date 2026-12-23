package hook_test

import (
	"strings"
	"testing"

	xwin "golang.org/x/sys/windows"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/hook"
)

// No second account exists on a runner, so the refusal of another user is checked on the
// pipe's access list: one entry, for the current user, with nothing inherited.
func TestPipeAccessListAdmitsOnlyTheCurrentUser(t *testing.T) {
	_, l, _ := newServer(t, nil, nil)
	u, err := xwin.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	// SDDL writes some accounts as two letters, so render the user the same way.
	owner, err := xwin.SecurityDescriptorFromString("O:" + u.User.Sid.String())
	if err != nil {
		t.Fatal(err)
	}
	me := strings.TrimPrefix(owner.String(), "O:")

	sd, err := xwin.GetNamedSecurityInfo(l.Hook, xwin.SE_FILE_OBJECT, xwin.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo: %v", err)
	}
	got := sd.String()
	if !strings.HasPrefix(got, "D:P") || strings.Count(got, "(") != 1 ||
		!strings.Contains(got, "(A;;") || !strings.HasSuffix(got, ";;;"+me+")") {
		t.Errorf("access list %q, want one protected allow entry for %s", got, me)
	}
}

func TestOnlyThePerUserPipeIsOpened(t *testing.T) {
	for _, ep := range []string{brand.HookPipe, brand.CtlPipe + "-someone", brand.HookPipe + `-a\b`} {
		l := layoutAt(t)
		l.Hook = ep
		s := hook.New(hook.Config{Layout: l})
		if err := s.Start(); err == nil {
			s.Close()
			t.Errorf("started on %q", ep)
		}
	}
}

func TestSecondServerOnTheSamePipeFails(t *testing.T) {
	_, l, _ := newServer(t, nil, nil)
	second := hook.New(hook.Config{Layout: l})
	if err := second.Start(); err == nil {
		second.Close()
		t.Fatal("a second server took the pipe of a running one")
	}
}
