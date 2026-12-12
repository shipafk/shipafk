package jsonschema

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	partWords = map[string]bool{"params": true, "result": true, "payload": true}
	caseRe    = regexp.MustCompile(`^[a-z0-9_-]+$`)
)

// fixtureTarget maps a fixture file name to its validation target.
func fixtureTarget(file string, invalid bool) (string, error) {
	segs := strings.Split(strings.TrimSuffix(file, ".json"), ".")
	part := -1
	for i, s := range segs {
		if partWords[s] {
			part = i
		}
	}
	if part < 1 {
		return "", errors.New("name must be <name>.<part>[.<case>].json with part params, result or payload")
	}
	rest := segs[part+1:]
	switch {
	case len(rest) > 1 || (len(rest) == 1 && !caseRe.MatchString(rest[0])):
		return "", errors.New("the case must match ^[a-z0-9_-]+$")
	case invalid && len(rest) == 0:
		return "", errors.New("an invalid fixture needs a case")
	}
	return strings.Join(segs[:part+1], "."), nil
}

// CheckFixtures checks every fixture of fixturesDir (and fixturesDir/invalid)
// against the schemas of schemaDir and reports every problem.
func CheckFixtures(schemaDir, fixturesDir string) error {
	set, err := loadSchemas(schemaDir)
	if err != nil {
		return err
	}
	var errs []error
	covered := map[string]bool{}
	for _, invalid := range []bool{false, true} {
		dir := fixturesDir
		if invalid {
			dir = filepath.Join(fixturesDir, "invalid")
		}
		ents, err := os.ReadDir(dir)
		if invalid && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			label := e.Name()
			if invalid {
				label = "invalid/" + label
			}
			problem := func(format string, a ...any) {
				errs = append(errs, fmt.Errorf("%s: %s", label, fmt.Sprintf(format, a...)))
			}
			target, err := fixtureTarget(e.Name(), invalid)
			if err != nil {
				problem("%v", err)
				continue
			}
			schema, ok := set.targets[target]
			if !ok {
				problem("no schema for %s", target)
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				return err
			}
			if bytes.Contains(b, []byte("…")) {
				problem("contains an ellipsis (U+2026); fixtures are concrete")
				continue
			}
			v, err := parse(b)
			if err != nil {
				problem("not valid JSON: %v", err)
				continue
			}
			verr := schema.check(v, "")
			switch {
			case invalid && verr == nil:
				problem("invalid fixture validates against %s", target)
			case !invalid && verr != nil:
				problem("%v", verr)
			case !invalid:
				covered[target] = true
			}
		}
	}
	for _, t := range slices.Sorted(maps.Keys(set.targets)) {
		if !covered[t] {
			errs = append(errs, fmt.Errorf("no valid fixture for %s", t))
		}
	}
	return errors.Join(errs...)
}
