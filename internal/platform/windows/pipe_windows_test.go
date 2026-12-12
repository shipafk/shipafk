package windows_test

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"net"
	"testing"
	"time"

	xwin "golang.org/x/sys/windows"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

// Windows runner only (CI-RUNNERS): the named-pipe Local registered by this package (CTLWIN).
// Each test uses its own pipe name, so a running daemon is never touched.

func testPipe(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return brand.CtlPipe + "-test-" + hex.EncodeToString(b)
}

func pipeLocal(t *testing.T) platform.Local {
	t.Helper()
	l, err := platform.CurrentLocal()
	if err != nil {
		t.Fatalf("no Local registered on Windows: %v", err)
	}
	return l
}

func listen(t *testing.T, ep string) net.Listener {
	t.Helper()
	ln, err := pipeLocal(t).Listen(ep)
	if err != nil {
		t.Fatalf("Listen(%s): %v", ep, err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func currentSID(t *testing.T) string {
	t.Helper()
	u, err := xwin.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	return u.User.Sid.String()
}

func TestF05_A1_namedPipeRoundTripForSeveralClients(t *testing.T) {
	ep := testPipe(t)
	ln := listen(t, ep)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err == nil {
					c.Write([]byte("re:" + line))
				}
			}(c)
		}
	}()
	for i, msg := range []string{"one\n", "two\n", "three\n"} {
		c, err := pipeLocal(t).Dial(ep)
		if err != nil {
			t.Fatalf("Dial %d: %v", i, err)
		}
		c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
		got, err := bufio.NewReader(c).ReadString('\n')
		c.Close()
		if err != nil || got != "re:"+msg {
			t.Fatalf("client %d read %q, %v; want %q", i, got, err, "re:"+msg)
		}
	}
}

func TestF05_A1_namedPipeAclIsOwnerOnly(t *testing.T) {
	ep := testPipe(t)
	listen(t, ep)
	sd, err := xwin.GetNamedSecurityInfo(ep, xwin.SE_FILE_OBJECT, xwin.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%s): %v", ep, err)
	}
	checkOwnerOnly(t, sd.String(), currentSID(t))
}

func TestF05_A1_namedPipeSecondListenerOnSameNameFails(t *testing.T) {
	ep := testPipe(t)
	listen(t, ep)
	if ln, err := pipeLocal(t).Listen(ep); err == nil {
		ln.Close()
		t.Fatal("a second Listen on a live pipe name succeeded: a squatter could take the pipe")
	}
}

func TestF05_A1_namedPipeDialWithoutListenerFails(t *testing.T) {
	if c, err := pipeLocal(t).Dial(testPipe(t)); err == nil {
		c.Close()
		t.Fatal("Dial reached a pipe nobody listens on")
	}
}

func TestF05_A1_namedPipeListenRefusesNonPipeEndpoint(t *testing.T) {
	ep := t.TempDir() + `\ctl.sock`
	if ln, err := pipeLocal(t).Listen(ep); err == nil {
		ln.Close()
		t.Fatalf("Listen(%s) succeeded: the Windows Local takes only \\\\.\\pipe\\ names", ep)
	}
}

func TestF05_A1_namedPipeCloseUnblocksAccept(t *testing.T) {
	ln := listen(t, testPipe(t))
	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if c != nil {
			c.Close()
		}
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	ln.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Accept returned a connection after Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept still blocked 5 s after Close")
	}
}
