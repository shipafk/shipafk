package integration

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
)

// localDir is the folder of <data>/ that holds the manifests added by the user.
const localDir = "integrations"

// Load merges the embedded manifests (<id>/integration.json at the root of embedded) with
// <dataDir>/integrations/<id>/integration.json. An invalid manifest is skipped with a log
// line that names the file and the field, never fatal. When an id exists in both sets the
// embedded one wins, even if the embedded manifest is itself invalid, so a local folder
// cannot stand in for a bundled integration. Symlinks in the data directory are not followed.
func Load(embedded fs.FS, dataDir string, log *slog.Logger) []Manifest {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var out []Manifest
	skip := func(file, reason string) { log.Warn("integration manifest skipped", "file", file, "reason", reason) }
	take := func(file, dirName string, data []byte, err error) {
		if errors.Is(err, fs.ErrNotExist) {
			log.Debug("no manifest in integration folder", "file", file)
			return
		}
		if err != nil {
			skip(file, readReason(err))
			return
		}
		m, e := parseNamed(data, dirName)
		if e != nil {
			skip(file, e.Error())
			return
		}
		out = append(out, *m)
	}

	bundled := map[string]bool{}
	if embedded != nil {
		entries, err := fs.ReadDir(embedded, ".")
		if err != nil {
			skip("embedded integrations", readReason(err))
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			bundled[e.Name()] = true
			file := path.Join(e.Name(), FileName)
			data, err := fs.ReadFile(embedded, file)
			take(file, e.Name(), data, err)
		}
	}

	if dataDir == "" {
		return out
	}
	root := filepath.Join(dataDir, localDir)
	if fi, err := os.Lstat(root); err != nil || !fi.IsDir() {
		if err == nil {
			skip(root, "not a directory (links are not followed)")
		} else if !errors.Is(err, fs.ErrNotExist) {
			skip(root, readReason(err))
		}
		return out
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		skip(root, readReason(err))
	}
	for _, e := range entries {
		file := filepath.Join(root, e.Name(), FileName)
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			skip(filepath.Join(root, e.Name()), "link is not followed")
		case !e.IsDir():
			log.Debug("not an integration folder", "file", filepath.Join(root, e.Name()))
		case bundled[e.Name()]:
			skip(file, "id: already provided by a bundled integration")
		default:
			data, err := readFile(file)
			take(file, e.Name(), data, err)
		}
	}
	return out
}

// RunValidate validates the manifest in dir and writes the findings to out, one line per
// finding as "file: field: message". It returns 0 for a valid manifest, 1 for an invalid
// one and 2 for a usage error.
func RunValidate(dir string, out io.Writer) int {
	if dir == "" {
		fmt.Fprintln(out, "usage: integration validate DIR")
		return 2
	}
	file := filepath.Join(dir, FileName)
	e := validate(file)
	if e == nil {
		return 0
	}
	for _, f := range e.Findings {
		fmt.Fprintf(out, "%s: %s\n", file, f)
	}
	return 1
}
