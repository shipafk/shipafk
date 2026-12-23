package session

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// vmStatTimeout bounds one run of vm_stat.
const vmStatTimeout = 5 * time.Second

// systemMemory is the free, inactive and speculative memory in bytes. It asks vm_stat,
// because reading the inactive pages in this process needs cgo.
func systemMemory() (uint64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), vmStatTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/vm_stat").Output()
	if err != nil {
		return 0, fmt.Errorf("session: vm_stat: %w", err)
	}
	return parseVMStat(string(out))
}

// parseVMStat reads the output of vm_stat: a heading that names the page size, then lines
// such as "Pages free:   1234.".
func parseVMStat(out string) (uint64, error) {
	_, rest, _ := strings.Cut(out, "page size of ")
	size, _, _ := strings.Cut(rest, " ")
	pageSize, err := strconv.ParseUint(size, 10, 64)
	if err != nil {
		return 0, errors.New("session: vm_stat names no page size")
	}
	wanted := map[string]bool{"Pages free": true, "Pages inactive": true, "Pages speculative": true}
	var pages uint64
	for line := range strings.Lines(out) {
		name, value, ok := strings.Cut(line, ":")
		if !ok || !wanted[name] {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(value), "."), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("session: vm_stat %q: %w", name, err)
		}
		pages += n
		delete(wanted, name)
	}
	if len(wanted) != 0 {
		return 0, errors.New("session: vm_stat lacks a page count")
	}
	return pages * pageSize, nil
}
