// Package balloon knows how much memory a hosted workspace has lent to its host. The host
// takes what is free while nothing needs it, and gives it back within about two seconds when
// a program asks for it. The kernel counts that memory as used, although it is there.
package balloon

import (
	"os"
	"strconv"
	"strings"

	"github.com/shipafk/shipafk/internal/brand"
)

// EnvAwakeFile is the variable that only a machine has that freezes when it is idle
// (package hosted). On any other machine a balloon can mean that the host itself is short of
// memory, and what it took may not come back. So nothing is counted there.
const EnvAwakeFile = brand.EnvPrefix + "AWAKE_FILE"

// Lent returns the bytes that the host gives back when they are needed. It is 0 on every
// machine but a hosted one, and when /proc/vmstat does not say it.
func Lent(readFile func(string) ([]byte, error)) uint64 {
	if os.Getenv(EnvAwakeFile) == "" {
		return 0
	}
	data, err := readFile("/proc/vmstat")
	if err != nil {
		return 0
	}
	var taken, returned uint64 // in pages, since the machine began
	for line := range strings.Lines(string(data)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch name {
		case "balloon_inflate":
			taken, err = strconv.ParseUint(value, 10, 64)
		case "balloon_deflate":
			returned, err = strconv.ParseUint(value, 10, 64)
		}
		if err != nil {
			return 0
		}
	}
	if returned >= taken {
		return 0
	}
	return (taken - returned) * uint64(os.Getpagesize())
}
