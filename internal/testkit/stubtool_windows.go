package testkit

import (
	"fmt"
	"strings"
)

// stubFile is the file name of the stub for the tool name; cmd finds it through PATHEXT.
func stubFile(name string) string { return name + ".cmd" }

// stubScript is the cmd script of a stub. It finds its sidecar files next to itself.
func stubScript(name string, exit int) string {
	return strings.ReplaceAll(fmt.Sprintf(`@echo off
>>"%%~dp0%[1]s.calls" echo.%%*
type "%%~dp0%[1]s.out"
type "%%~dp0%[1]s.err" 1>&2
exit /b %[2]d
`, name, exit), "\n", "\r\n")
}
