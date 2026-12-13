package project

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/fs/confine"
)

// Settings are the project file keys read in M3.
type Settings struct {
	Shell string
}

// maxProjectFile bounds the bytes read from a project file.
const maxProjectFile = 1 << 20

// knownKeys are the project file keys of SPEC 6.6; later milestones read the rest.
var knownKeys = map[string]bool{
	"schema": true, "shell": true, "setup": true, "check": true, "check_timeout_s": true, "landing": true,
	"push_on_land": true, "env_globs": true, "worktree_include": true, "environments": true, "actions": true,
	"databases": true,
}

// LoadSettings reads the project file in dir through the confinement root (no escaping
// symlink, FIFO or device is opened). A missing file yields zero Settings silently; an
// unreadable or invalid file, a shell that is not a string or unknown keys yield one
// warning that names no value, and never an error.
func LoadSettings(dir string, log *slog.Logger) Settings {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var st Settings
	problem := readSettings(dir, &st)
	if problem != "" {
		log.Warn("project file partly ignored", "file", brand.ProjectFile, "problem", problem)
	}
	return st
}

func readSettings(dir string, st *Settings) string {
	root, err := confine.OpenRoot(dir)
	if err != nil {
		return "project folder not readable"
	}
	defer root.Close()
	f, err := root.Open(brand.ProjectFile)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		return "not a readable regular file"
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxProjectFile+1))
	if err != nil || len(b) > maxProjectFile {
		return "not readable or too large"
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(b, &obj) != nil || obj == nil {
		return "not a JSON object"
	}
	var problem string
	if raw, ok := obj["shell"]; ok && json.Unmarshal(raw, &st.Shell) != nil {
		st.Shell, problem = "", "shell is not a string"
	}
	for k := range obj {
		if !knownKeys[k] {
			return "unknown keys"
		}
	}
	return problem
}
