package session

import (
	"bufio"
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/shipafk/shipafk/internal/balloon"
)

// systemMemory is the memory in bytes that new processes can use without swapping:
// MemAvailable of /proc/meminfo, and what a hosted machine gets back when it needs it.
func systemMemory() (uint64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		// MemAvailable:   12345678 kB
		fields := strings.Fields(lines.Text())
		if len(fields) == 3 && fields[0] == "MemAvailable:" && fields[2] == "kB" {
			kib, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return kib*1024 + balloon.Lent(os.ReadFile), nil
		}
	}
	if err := lines.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("session: /proc/meminfo has no MemAvailable")
}
