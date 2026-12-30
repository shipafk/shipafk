package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/rpc"
)

// Settings is the content of the project file.
type Settings struct {
	Shell, Setup, Check, Landing string
	CheckTimeout                 time.Duration
	PushOnLand                   bool
	ContinueAfterRestart         bool
	EnvGlobs, WorktreeInclude    []string
	Environments                 map[string]Environment
	Actions                      []Action
	Databases                    []Database
}

// Environment is one entry of environments.
type Environment struct {
	EnvFile   string
	Protected bool
	MinRole   rpc.Role
}

// Action is one entry of actions.
type Action struct {
	ID, Label, Kind, Command, Environment string
	Port                                  int
	RequireCleanMain                      bool
	KeepAlive                             bool // only ever set on a service
}

// Database is one entry of databases.
type Database struct {
	ID, Engine, Image string
	Port              int
	Env               map[string]string
}

// maxProjectFile bounds the bytes read from a project file.
const maxProjectFile = 1 << 20

// Limits on the entries of a project file.
const (
	maxActions      = 200
	maxEnvironments = 50
	maxDatabases    = 20
	maxGlobs        = 100

	minCheckTimeoutS     = 10
	maxCheckTimeoutS     = 7200
	defaultCheckTimeoutS = 900
)

var entryID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

var (
	knownKeys = keySet("schema", "shell", "setup", "check", "check_timeout_s", "landing",
		"push_on_land", "continue_after_restart", "env_globs", "worktree_include", "environments", "actions", "databases")
	environmentKeys = keySet("env_file", "protected", "min_role")
	actionKeys      = keySet("id", "label", "kind", "command", "environment", "port", "require_clean_main",
		"keep_alive")
	databaseKeys = keySet("id", "engine", "image", "port", "env")
)

func keySet(keys ...string) map[string]bool {
	set := make(map[string]bool, len(keys))
	for _, k := range keys {
		set[k] = true
	}
	return set
}

// object is a JSON object whose values are not decoded yet.
type object = map[string]json.RawMessage

// LoadSettings reads the project file in dir through the confinement root (no escaping
// symlink, FIFO or device is opened). A missing file yields the defaults silently. An
// unreadable or invalid file yields the defaults and one warning. A bad entry is dropped
// with one warning that names its key path, and the rest still loads. No warning quotes a
// value, and there is never an error.
func LoadSettings(dir string, log *slog.Logger) Settings {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	p := &parser{log: log}
	st := Settings{
		CheckTimeout: defaultCheckTimeoutS * time.Second,
		PushOnLand:   true,

		ContinueAfterRestart: true,
		EnvGlobs:             []string{".env", ".env.*"},
		WorktreeInclude:      []string{},
	}
	obj, problem := readProjectFile(dir)
	if problem != "" {
		log.Warn("project file ignored", "file", brand.ProjectFile, "problem", problem)
		return st
	}
	p.settings(obj, &st)
	return st
}

// readProjectFile returns the top level object of the project file, or why there is none.
// A missing file has neither.
func readProjectFile(dir string) (object, string) {
	root, err := confine.OpenRoot(dir)
	if err != nil {
		return nil, "project folder not readable"
	}
	defer root.Close()
	f, err := root.Open(brand.ProjectFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ""
	}
	if err != nil {
		return nil, "not a readable regular file"
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxProjectFile+1))
	if err != nil || len(b) > maxProjectFile {
		return nil, "not readable or too large"
	}
	var obj object
	if json.Unmarshal(b, &obj) != nil || obj == nil {
		return nil, "not a JSON object"
	}
	return obj, ""
}

// parser turns the decoded objects into Settings and reports what it drops.
type parser struct{ log *slog.Logger }

// warn reports one dropped or ignored part. key is a path built from known key names,
// indexes and valid ids only, so that no text of the file reaches the log.
func (p *parser) warn(key, problem string) {
	p.log.Warn("project file partly ignored", "file", brand.ProjectFile, "key", key, "problem", problem)
}

func (p *parser) unknownKeys(at string, obj object, known map[string]bool) {
	for k := range obj {
		if !known[k] {
			p.warn(at, "unknown keys")
			return
		}
	}
}

// decode reads obj[key] into dst. An absent or null key leaves dst as it is and is not
// present. A value of the wrong type leaves dst as it is and is not ok.
func decode[T any](obj object, key string, dst *T) (present, ok bool) {
	raw, found := obj[key]
	if !found || string(raw) == "null" {
		return false, true
	}
	var v T
	if json.Unmarshal(raw, &v) != nil {
		return true, false
	}
	*dst = v
	return true, true
}

// optional reads a key whose bad value is dropped alone.
func optional[T any](p *parser, obj object, key string, dst *T) {
	if _, ok := decode(obj, key, dst); !ok {
		p.warn(key, "wrong type")
	}
}

func (p *parser) settings(obj object, st *Settings) {
	p.unknownKeys("", obj, knownKeys)
	var schema int
	optional(p, obj, "schema", &schema)
	optional(p, obj, "shell", &st.Shell)
	optional(p, obj, "setup", &st.Setup)
	optional(p, obj, "check", &st.Check)
	optional(p, obj, "push_on_land", &st.PushOnLand)
	optional(p, obj, "continue_after_restart", &st.ContinueAfterRestart)

	var landing string
	if present, ok := decode(obj, "landing", &landing); !ok {
		p.warn("landing", "wrong type")
	} else if present {
		if landing == "queue" || landing == "pr" {
			st.Landing = landing
		} else {
			p.warn("landing", "unknown kind")
		}
	}

	var seconds int
	if present, ok := decode(obj, "check_timeout_s", &seconds); !ok {
		p.warn("check_timeout_s", "wrong type")
	} else if present {
		if seconds >= minCheckTimeoutS && seconds <= maxCheckTimeoutS {
			st.CheckTimeout = time.Duration(seconds) * time.Second
		} else {
			p.warn("check_timeout_s", "out of range")
		}
	}

	p.globs(obj, "env_globs", &st.EnvGlobs)
	p.globs(obj, "worktree_include", &st.WorktreeInclude)
	// Environments come first: an action must name one that loaded.
	p.environments(obj, st)
	p.actions(obj, st)
	p.databases(obj, st)
}

// list returns the elements of the array obj[key], cut to limit.
func (p *parser) list(obj object, key string, limit int) ([]json.RawMessage, bool) {
	var items []json.RawMessage
	present, ok := decode(obj, key, &items)
	if !ok {
		p.warn(key, "wrong type")
	}
	if !present || !ok {
		return nil, false
	}
	if len(items) > limit {
		p.warn(key, "too many entries")
		items = items[:limit]
	}
	return items, true
}

// globs replaces dst with the usable patterns of obj[key].
func (p *parser) globs(obj object, key string, dst *[]string) {
	items, ok := p.list(obj, key, maxGlobs)
	if !ok {
		return
	}
	out := []string{}
	for i, raw := range items {
		var g string
		if json.Unmarshal(raw, &g) != nil || !validGlob(g) {
			p.warn(fmt.Sprintf("%s[%d]", key, i), "not a relative pattern")
			continue
		}
		out = append(out, g)
	}
	*dst = out
}

// validGlob reports whether g is a well formed pattern that stays inside the project on
// every system. A backslash is refused: it separates paths on Windows and could also
// spell ".." as an escape.
func validGlob(g string) bool {
	if g == "" || strings.HasPrefix(g, "/") || strings.Contains(g, `\`) || strings.Contains(g, "..") {
		return false
	}
	if len(g) >= 2 && g[1] == ':' { // a Windows drive
		return false
	}
	_, err := path.Match(g, "")
	return err == nil
}

func (p *parser) environments(obj object, st *Settings) {
	var all map[string]json.RawMessage
	present, ok := decode(obj, "environments", &all)
	if !ok {
		p.warn("environments", "wrong type")
	}
	if !present || !ok {
		return
	}
	// A JSON object has no order, so the limit keeps the first names in sorted order.
	names := slices.Sorted(maps.Keys(all))
	if len(names) > maxEnvironments {
		p.warn("environments", "too many entries")
		names = names[:maxEnvironments]
	}
	st.Environments = make(map[string]Environment, len(names))
	for _, name := range names {
		if !entryID.MatchString(name) {
			p.warn("environments", "bad id")
			continue
		}
		if env, ok := p.environment("environments."+name, all[name]); ok {
			st.Environments[name] = env
		}
	}
}

// environment reads one entry. Any bad field drops the whole entry, so that a damaged
// protected environment is never used as an unprotected one.
func (p *parser) environment(at string, raw json.RawMessage) (Environment, bool) {
	var env Environment
	obj, ok := p.entry(at, raw, environmentKeys)
	if !ok {
		return env, false
	}
	var role string
	if !field(p, at, obj, "env_file", &env.EnvFile) ||
		!field(p, at, obj, "protected", &env.Protected) ||
		!field(p, at, obj, "min_role", &role) {
		return env, false
	}
	env.MinRole = rpc.RoleMember
	if env.Protected {
		env.MinRole = rpc.RoleAdmin
	}
	if present, _ := decode(obj, "min_role", &role); present {
		roles := []rpc.Role{rpc.RoleViewer, rpc.RoleMember, rpc.RoleAdmin, rpc.RoleOwner}
		i := slices.IndexFunc(roles, func(r rpc.Role) bool { return r.String() == role })
		if i < 0 {
			p.warn(at+".min_role", "unknown kind")
			return env, false
		}
		env.MinRole = roles[i]
	}
	return env, true
}

// entry decodes one element as an object and reports keys it does not know.
func (p *parser) entry(at string, raw json.RawMessage, known map[string]bool) (object, bool) {
	var obj object
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		p.warn(at, "wrong type")
		return nil, false
	}
	p.unknownKeys(at, obj, known)
	return obj, true
}

// field reads one field of an entry and reports a wrong type.
func field[T any](p *parser, at string, obj object, key string, dst *T) bool {
	_, ok := decode(obj, key, dst)
	if !ok {
		p.warn(at+"."+key, "wrong type")
	}
	return ok
}

// port reads the optional port of an entry. An absent port is 0.
func (p *parser) port(at string, obj object, dst *int) bool {
	var n int
	present, ok := decode(obj, "port", &n)
	switch {
	case !ok:
		p.warn(at+".port", "wrong type")
	case present && (n < 1 || n > 65535):
		p.warn(at+".port", "out of range")
	default:
		*dst = n
		return true
	}
	return false
}

// id reads the required id of an entry and refuses one already taken.
func (p *parser) id(at string, obj object, taken map[string]bool, dst *string) bool {
	if !field(p, at, obj, "id", dst) {
		return false
	}
	switch {
	case !entryID.MatchString(*dst):
		p.warn(at+".id", "bad id")
	case taken[*dst]:
		p.warn(at+".id", "duplicate id")
	default:
		return true
	}
	return false
}

func (p *parser) actions(obj object, st *Settings) {
	items, _ := p.list(obj, "actions", maxActions)
	taken := map[string]bool{}
	for i, raw := range items {
		at := fmt.Sprintf("actions[%d]", i)
		if a, ok := p.action(at, raw, taken, st.Environments); ok {
			taken[a.ID] = true
			st.Actions = append(st.Actions, a)
		}
	}
}

func (p *parser) action(at string, raw json.RawMessage, taken map[string]bool, envs map[string]Environment) (Action, bool) {
	var a Action
	obj, ok := p.entry(at, raw, actionKeys)
	if !ok || !p.id(at, obj, taken, &a.ID) ||
		!field(p, at, obj, "label", &a.Label) ||
		!field(p, at, obj, "kind", &a.Kind) ||
		!field(p, at, obj, "command", &a.Command) ||
		!field(p, at, obj, "environment", &a.Environment) ||
		!p.port(at, obj, &a.Port) ||
		!field(p, at, obj, "require_clean_main", &a.RequireCleanMain) ||
		!field(p, at, obj, "keep_alive", &a.KeepAlive) {
		return a, false
	}
	if a.Kind != "service" && a.Kind != "task" {
		p.warn(at+".kind", "unknown kind")
		return a, false
	}
	if a.Command == "" {
		p.warn(at+".command", "missing")
		return a, false
	}
	if _, listed := envs[a.Environment]; a.Environment != "" && !listed {
		p.warn(at+".environment", "environment not listed")
		return a, false
	}
	// Last, so that a dropped action has one warning only.
	if a.KeepAlive && a.Kind != "service" {
		p.warn(at+".keep_alive", "only for a service")
		a.KeepAlive = false
	}
	return a, true
}

func (p *parser) databases(obj object, st *Settings) {
	items, _ := p.list(obj, "databases", maxDatabases)
	taken := map[string]bool{}
	for i, raw := range items {
		at := fmt.Sprintf("databases[%d]", i)
		if d, ok := p.database(at, raw, taken); ok {
			taken[d.ID] = true
			st.Databases = append(st.Databases, d)
		}
	}
}

func (p *parser) database(at string, raw json.RawMessage, taken map[string]bool) (Database, bool) {
	var d Database
	obj, ok := p.entry(at, raw, databaseKeys)
	if !ok || !p.id(at, obj, taken, &d.ID) ||
		!field(p, at, obj, "engine", &d.Engine) ||
		!field(p, at, obj, "image", &d.Image) ||
		!p.port(at, obj, &d.Port) {
		return d, false
	}
	if d.Engine != "postgres" && d.Engine != "mysql" {
		p.warn(at+".engine", "unknown kind")
		return d, false
	}
	// Pointers tell a null value, which is not a string, from an empty one.
	var env map[string]*string
	if !field(p, at, obj, "env", &env) {
		return d, false
	}
	if env != nil {
		d.Env = make(map[string]string, len(env))
	}
	for k, v := range env {
		if v == nil {
			p.warn(at+".env", "wrong type")
			return d, false
		}
		d.Env[k] = *v
	}
	return d, true
}
