//go:build !windows

package testkit

import "fmt"

// stubFile is the file name of the stub for the tool name.
func stubFile(name string) string { return name }

// stubScript is the sh script of a stub. It finds its sidecar files next to itself.
func stubScript(name string, exit int) string {
	return fmt.Sprintf(`#!/bin/sh
d=${0%%/*}
printf '%%s\n' "$*" >> "$d/%[1]s.calls"
cat "$d/%[1]s.out"
cat "$d/%[1]s.err" >&2
exit %[2]d
`, name, exit)
}
