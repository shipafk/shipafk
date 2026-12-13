package integration

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/shipafk/shipafk/internal/clock"
)

// Detected is the outcome of a detect command: StatusMissing (no binary, or a version below
// min_version) or StatusInstalled with the version found.
type Detected struct {
	Status  ConnStatus
	Version string
}

// RunDetect runs the detect command of a manifest. A missing binary, a command that exits
// non-zero, or a version below min_version (or none found when min_version is set) is
// StatusMissing with a nil error. A manifest without a detect command is always installed.
// The command is bounded by StatusTimeout, like the status command.
func RunDetect(ctx context.Context, d Detect) (Detected, error) {
	if len(d.Command) == 0 {
		return Detected{Status: StatusInstalled}, nil
	}
	var re *regexp.Regexp
	if d.VersionRegex != "" {
		var err error
		if re, err = regexp.Compile(d.VersionRegex); err != nil {
			return Detected{}, fmt.Errorf("integration: version_regex: %w", err)
		}
	}
	r, err := runTool(ctx, clock.Real{}, d.Command, nil)
	if err != nil {
		return Detected{}, err
	}
	switch {
	case r.timedOut:
		return Detected{}, fmt.Errorf("integration: the detect command timed out after %s", StatusTimeout)
	case r.startErr != nil, r.exit != 0:
		return Detected{Status: StatusMissing}, nil
	}
	version := firstGroup(re, r.out)
	if d.MinVersion != "" {
		if version == "" {
			return Detected{Status: StatusMissing}, nil
		}
		cmp, err := CompareVersions(version, d.MinVersion)
		if err != nil {
			return Detected{}, err
		}
		if cmp < 0 {
			return Detected{Status: StatusMissing}, nil
		}
	}
	return Detected{Status: StatusInstalled, Version: version}, nil
}

// CompareVersions compares two dotted numeric versions: -1, 0 or 1. A missing trailing
// element counts as 0 (4.0 equals 4.0.0); anything that is not dotted numbers is an error.
func CompareVersions(a, b string) (int, error) {
	pa, err := versionParts(a)
	if err != nil {
		return 0, err
	}
	pb, err := versionParts(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y uint64
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		switch {
		case x < y:
			return -1, nil
		case x > y:
			return 1, nil
		}
	}
	return 0, nil
}

func versionParts(v string) ([]uint64, error) {
	if v == "" {
		return nil, errors.New("integration: a version is empty")
	}
	var out []uint64
	for _, p := range strings.Split(v, ".") {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil { // not digits, empty or too large
			return nil, errors.New("integration: a version is not dotted numbers")
		}
		out = append(out, n)
	}
	return out, nil
}
