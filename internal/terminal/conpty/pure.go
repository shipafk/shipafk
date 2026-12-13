// Package conpty is the Windows terminal.Spawner of F-09: a child on a pseudo console
// (ConPTY) inside a job object that kills the whole process tree when it is closed. Off
// Windows the package only compiles: Start returns an error that wraps
// errors.ErrUnsupported and internal/terminal/ptyunix is the backend.
//
// This file holds the parts that build and are tested on every OS. Neither the terminal
// bytes nor environment values nor arguments are ever logged or put in an error.
package conpty

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/terminal"
)

// Spawner starts processes on a pseudo console.
type Spawner struct{}

// New returns a Spawner.
func New() *Spawner { return &Spawner{} }

// errNotImplemented is what a pseudo console cannot do: any Start off Windows, and a
// signal other than an interrupt or a kill.
var errNotImplemented = fmt.Errorf("conpty: %w", errors.ErrUnsupported)

// Windows SDK values (winbase.h, winnt.h). This file builds on every OS, so it cannot
// import golang.org/x/sys/windows.
const (
	extendedStartupInfo = 0x00080000 // EXTENDED_STARTUPINFO_PRESENT
	unicodeEnvironment  = 0x00000400 // CREATE_UNICODE_ENVIRONMENT
	killOnJobClose      = 0x00002000 // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
)

// Proc thread attribute ids (winbase.h): the attribute number ORed with
// PROC_THREAD_ATTRIBUTE_INPUT. x/sys/windows defines the pseudo console one, not the job list.
const (
	attrInput         = 0x00020000     // PROC_THREAD_ATTRIBUTE_INPUT
	attrJobList       = 13 | attrInput // PROC_THREAD_ATTRIBUTE_JOB_LIST
	attrPseudoConsole = 22 | attrInput // PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE
)

// attr is the arguments of one UpdateProcThreadAttribute call.
type attr struct {
	id    uintptr
	value unsafe.Pointer
	size  uintptr
}

// startAttrs are the attribute list entries of a child. The pseudo console attribute takes
// the HPCON value itself, not its address, and sizeof(HPCON). The job list takes the
// address of one job handle and sizeof(HANDLE): the child is in the job before its first
// instruction, so nothing it starts can escape. job must stay valid until CreateProcess
// returns.
func startAttrs(hpc, job *uintptr) []attr {
	return []attr{
		{attrPseudoConsole, *(*unsafe.Pointer)(unsafe.Pointer(hpc)), unsafe.Sizeof(*hpc)},
		{attrJobList, unsafe.Pointer(job), unsafe.Sizeof(*job)},
	}
}

// creationFlags are the CreateProcess flags: the attribute list (pseudo console and job)
// and a UTF-16 environment block. Nothing that detaches the child from the pseudo console
// or lets it break away from the job.
func creationFlags() uint32 { return extendedStartupInfo | unicodeEnvironment }

// jobLimitFlags are the job's basic limit flags: closing the last job handle (Close, or the
// daemon dying) kills every process in it; breakaway stays forbidden.
func jobLimitFlags() uint32 { return killOnJobClose }

// commandLine quotes path and args into one CreateProcess command line that
// CommandLineToArgvW and the C runtime split back into exactly path and args. The program
// name has no escape syntax, so a double quote in it is refused; a NUL cannot be passed.
func commandLine(path string, args []string) (string, error) {
	if path == "" {
		return "", errors.New("conpty: empty program path")
	}
	if strings.ContainsAny(path, "\"\x00") {
		return "", errors.New("conpty: the program path holds a double quote or a NUL")
	}
	for _, a := range args {
		if strings.IndexByte(a, 0) >= 0 {
			return "", errors.New("conpty: an argument holds a NUL")
		}
	}
	var b strings.Builder
	if strings.IndexFunc(path, func(r rune) bool { return r <= ' ' }) >= 0 {
		b.WriteString(`"` + path + `"`) // the program name is verbatim up to the next quote
	} else {
		b.WriteString(path)
	}
	for _, a := range args {
		b.WriteByte(' ')
		b.WriteString(quoteArg(a))
	}
	return b.String(), nil
}

// quoteArg quotes one argument: inside quotes a double quote is preceded by one backslash
// and the backslashes before it are doubled, as are the backslashes before the closing
// quote; elsewhere backslashes are literal.
func quoteArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n\v\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes+1))
			slashes = 0
		default:
			slashes = 0
		}
		b.WriteByte(s[i])
	}
	b.WriteString(strings.Repeat(`\`, slashes))
	b.WriteByte('"')
	return b.String()
}

// childEnv is the daemon environment without brand-prefixed variables (any case, as
// Windows names are case-insensitive), then extra, then the terminal type. A later entry
// for the same name wins in envBlock.
func childEnv(daemon, extra []string) []string {
	p := brand.EnvPrefix
	env := make([]string, 0, len(daemon)+len(extra)+2)
	for _, kv := range daemon {
		if len(kv) < len(p) || !strings.EqualFold(kv[:len(p)], p) {
			env = append(env, kv)
		}
	}
	env = append(env, extra...)
	return append(env, "TERM=xterm-256color", "COLORTERM=truecolor")
}

// envBlock builds the CreateProcess environment: UTF-16 "name=value" entries, each ended
// by a NUL, sorted by upper-cased name in code-unit order, the whole ended by one more NUL.
// A later entry replaces an earlier one whose name differs only in case; empty entries are
// dropped. The name of "=C:=C:\x" is "=C:".
func envBlock(env []string) ([]uint16, error) {
	type entry struct {
		key []uint16
		kv  string
	}
	var list []entry
	at := map[string]int{}
	for _, kv := range env {
		if strings.IndexByte(kv, 0) >= 0 {
			return nil, errors.New("conpty: an environment entry holds a NUL")
		}
		if kv == "" {
			continue
		}
		name := kv
		if i := strings.IndexByte(kv[1:], '='); i >= 0 {
			name = kv[:i+1]
		}
		up := strings.ToUpper(name)
		if i, ok := at[up]; ok {
			list[i].kv = kv
			continue
		}
		at[up] = len(list)
		list = append(list, entry{utf16.Encode([]rune(up)), kv})
	}
	slices.SortFunc(list, func(a, b entry) int { return slices.Compare(a.key, b.key) })
	var block []uint16
	for _, e := range list {
		block = append(block, utf16.Encode([]rune(e.kv))...)
		block = append(block, 0)
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	return append(block, 0), nil
}

// exitStatus maps a GetExitCodeProcess value. Windows has no signals: the code is the
// 32-bit value read as signed, as cmd's %ERRORLEVEL% and PowerShell's $LASTEXITCODE show
// it, so an NTSTATUS such as STATUS_CONTROL_C_EXIT keeps all its bits.
func exitStatus(code uint32) terminal.ExitStatus {
	return terminal.ExitStatus{Code: int(int32(code))}
}

// sigAction is what Process.Signal does for a signal.
type sigAction int

const (
	sigUnsupported sigAction = iota
	sigCtrlC                 // write 0x03 to the pseudo console input
	sigTerminate             // TerminateJobObject
)

// signalAction maps a signal to its action: an interrupt (os.Interrupt) is Ctrl-C; a kill
// (os.Kill), a hangup (the manager's close) and a terminate end the job; nothing else has
// a Windows equivalent.
func signalAction(sig os.Signal) sigAction {
	switch sig {
	case syscall.SIGINT:
		return sigCtrlC
	case syscall.SIGKILL, syscall.SIGHUP, syscall.SIGTERM:
		return sigTerminate
	}
	return sigUnsupported
}
