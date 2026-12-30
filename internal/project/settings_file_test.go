package project_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
)

const sfExample = `{
  "schema": 1,
  "shell": "bash",
  "setup": "npm ci",
  "check": "npm test",
  "check_timeout_s": 900,
  "landing": "queue",
  "push_on_land": true,
  "env_globs": [".env", ".env.*"],
  "worktree_include": [".env", ".env.local"],
  "environments": {
    "local":      {"env_file": ".env"},
    "staging":    {"env_file": ".env.staging"},
    "production": {"env_file": ".env.production", "protected": true, "min_role": "admin"}
  },
  "actions": [
    {"id": "dev", "label": "Dev server", "kind": "service", "command": "npm run dev", "port": 3000},
    {"id": "deploy-staging", "label": "Deploy to staging", "kind": "task",
     "command": "wrangler deploy --env staging", "environment": "staging"},
    {"id": "deploy-prod", "label": "Deploy to production", "kind": "task",
     "command": "wrangler deploy --env production", "environment": "production", "require_clean_main": true}
  ],
  "databases": [
    {"id": "main", "engine": "postgres", "image": "postgres:17", "port": 5432,
     "env": {"DATABASE_URL": "postgres://{user}:{password}@127.0.0.1:{port}/{database}"}}
  ]
}`

// sfMark is put into bad values; no warning may quote it.
const sfMark = "zzmark"

type sfWarning struct{ Key, Problem string }

func sfDefaults() project.Settings {
	return project.Settings{
		CheckTimeout: 900 * time.Second,
		PushOnLand:   true,

		ContinueAfterRestart: true,
		EnvGlobs:             []string{".env", ".env.*"},
		WorktreeInclude:      []string{},
	}
}

// sfLoadDir loads dir and returns the settings, the warnings and the log text without times.
func sfLoadDir(t *testing.T, dir string) (project.Settings, []sfWarning, string) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
	st := project.LoadSettings(dir, log)
	var warnings []sfWarning
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec struct{ Level, Key, Problem string }
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %v", err)
		}
		if rec.Level != "WARN" {
			t.Errorf("log level = %q, want WARN", rec.Level)
		}
		warnings = append(warnings, sfWarning{rec.Key, rec.Problem})
	}
	return st, warnings, buf.String()
}

func sfLoad(t *testing.T, content string) (project.Settings, []sfWarning, string) {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, brand.ProjectFile), content, 0o644)
	return sfLoadDir(t, dir)
}

func sfCheck(t *testing.T, got, want project.Settings) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("settings = %#v\nwant %#v", got, want)
	}
}

func TestF10_B_projectFileExampleLoadsWhole(t *testing.T) {
	got, warnings, out := sfLoad(t, sfExample)
	if len(warnings) != 0 {
		t.Errorf("warnings: %s", out)
	}
	sfCheck(t, got, project.Settings{
		Shell:        "bash",
		Setup:        "npm ci",
		Check:        "npm test",
		Landing:      "queue",
		CheckTimeout: 900 * time.Second,
		PushOnLand:   true,

		ContinueAfterRestart: true,
		EnvGlobs:             []string{".env", ".env.*"},
		WorktreeInclude:      []string{".env", ".env.local"},
		Environments: map[string]project.Environment{
			"local":      {EnvFile: ".env", MinRole: rpc.RoleMember},
			"staging":    {EnvFile: ".env.staging", MinRole: rpc.RoleMember},
			"production": {EnvFile: ".env.production", Protected: true, MinRole: rpc.RoleAdmin},
		},
		Actions: []project.Action{
			{ID: "dev", Label: "Dev server", Kind: "service", Command: "npm run dev", Port: 3000},
			{ID: "deploy-staging", Label: "Deploy to staging", Kind: "task",
				Command: "wrangler deploy --env staging", Environment: "staging"},
			{ID: "deploy-prod", Label: "Deploy to production", Kind: "task",
				Command: "wrangler deploy --env production", Environment: "production", RequireCleanMain: true},
		},
		Databases: []project.Database{{
			ID: "main", Engine: "postgres", Image: "postgres:17", Port: 5432,
			Env: map[string]string{"DATABASE_URL": "postgres://{user}:{password}@127.0.0.1:{port}/{database}"},
		}},
	})
}

func TestF10_B_projectFileBadEntryIsDroppedAlone(t *testing.T) {
	const (
		act = `{"id":"a","kind":"task","command":"make"}`
		db  = `{"id":"d","engine":"mysql"}`
		env = `"ok":{}`
	)
	goodAction := project.Action{ID: "a", Kind: "task", Command: "make"}
	actions := func(st *project.Settings) { st.Actions = []project.Action{goodAction} }
	databases := func(st *project.Settings) { st.Databases = []project.Database{{ID: "d", Engine: "mysql"}} }
	envs := func(st *project.Settings) {
		st.Environments = map[string]project.Environment{"ok": {MinRole: rpc.RoleMember}}
	}
	setup := func(st *project.Settings) { st.Setup = "make" }
	none := func(*project.Settings) {}

	badAction := func(entry string) string { return `{"actions":[` + act + `,` + entry + `]}` }
	badDB := func(entry string) string { return `{"databases":[` + db + `,` + entry + `]}` }
	badEnv := func(entry string) string { return `{"environments":{` + env + `,` + entry + `}}` }

	for name, tc := range map[string]struct {
		content, key string
		want         func(*project.Settings)
	}{
		"schema type":       {`{"schema":"zzmark","setup":"make"}`, "schema", setup},
		"shell type":        {`{"shell":424242,"setup":"make"}`, "shell", setup},
		"setup type":        {`{"setup":["zzmark"]}`, "setup", none},
		"check type":        {`{"check":424242,"setup":"make"}`, "check", setup},
		"push type":         {`{"push_on_land":"zzmark","setup":"make"}`, "push_on_land", setup},
		"landing type":      {`{"landing":424242,"setup":"make"}`, "landing", setup},
		"landing kind":      {`{"landing":"zzmark","setup":"make"}`, "landing", setup},
		"timeout type":      {`{"check_timeout_s":"zzmark"}`, "check_timeout_s", none},
		"timeout fraction":  {`{"check_timeout_s":424242.5}`, "check_timeout_s", none},
		"timeout low":       {`{"check_timeout_s":9}`, "check_timeout_s", none},
		"timeout high":      {`{"check_timeout_s":7201}`, "check_timeout_s", none},
		"globs type":        {`{"env_globs":"zzmark"}`, "env_globs", none},
		"include type":      {`{"worktree_include":{"zzmark":1}}`, "worktree_include", none},
		"environments type": {`{"environments":["zzmark"]}`, "environments", none},
		"environment type":  {badEnv(`"bad":"zzmark"`), "environments.bad", envs},
		"environment name":  {badEnv(`"Bad zzmark":{}`), "environments", envs},
		"env_file type":     {badEnv(`"bad":{"env_file":424242}`), "environments.bad.env_file", envs},
		"protected type":    {badEnv(`"bad":{"protected":"zzmark"}`), "environments.bad.protected", envs},
		"min_role type":     {badEnv(`"bad":{"min_role":424242}`), "environments.bad.min_role", envs},
		"min_role kind":     {badEnv(`"bad":{"min_role":"zzmark"}`), "environments.bad.min_role", envs},
		"min_role empty":    {badEnv(`"bad":{"min_role":""}`), "environments.bad.min_role", envs},
		"actions type":      {`{"actions":{"zzmark":1}}`, "actions", none},
		"action type":       {badAction(`"zzmark"`), "actions[1]", actions},
		"action null":       {badAction(`null`), "actions[1]", actions},
		"action no id":      {badAction(`{"kind":"task","command":"zzmark"}`), "actions[1].id", actions},
		"action bad id":     {badAction(`{"id":"Zzmark!","kind":"task","command":"c"}`), "actions[1].id", actions},
		"action duplicate":  {badAction(`{"id":"a","kind":"task","command":"zzmark"}`), "actions[1].id", actions},
		"action label type": {badAction(`{"id":"b","label":424242,"kind":"task","command":"c"}`), "actions[1].label", actions},
		"action kind":       {badAction(`{"id":"b","kind":"zzmark","command":"c"}`), "actions[1].kind", actions},
		"action no command": {badAction(`{"id":"b","kind":"task"}`), "actions[1].command", actions},
		"action command":    {badAction(`{"id":"b","kind":"task","command":["zzmark"]}`), "actions[1].command", actions},
		"action env":        {badAction(`{"id":"b","kind":"task","command":"c","environment":"zzmark"}`), "actions[1].environment", actions},
		"port zero":         {badAction(`{"id":"b","kind":"task","command":"c","port":0}`), "actions[1].port", actions},
		"port high":         {badAction(`{"id":"b","kind":"task","command":"c","port":65536}`), "actions[1].port", actions},
		"port type":         {badAction(`{"id":"b","kind":"task","command":"c","port":"zzmark"}`), "actions[1].port", actions},
		"third action port": {`{"actions":[` + act + `,{"id":"b","kind":"task","command":"make"},{"id":"c","kind":"task","command":"c","port":424242}]}`,
			"actions[2].port", func(st *project.Settings) {
				st.Actions = []project.Action{goodAction, {ID: "b", Kind: "task", Command: "make"}}
			}},
		"clean main type": {badAction(`{"id":"b","kind":"task","command":"c","require_clean_main":"zzmark"}`),
			"actions[1].require_clean_main", actions},
		"keep alive type": {badAction(`{"id":"b","kind":"service","command":"c","keep_alive":"zzmark"}`),
			"actions[1].keep_alive", actions},
		"keep alive number": {badAction(`{"id":"b","kind":"service","command":"c","keep_alive":424242}`),
			"actions[1].keep_alive", actions},
		"databases type":     {`{"databases":"zzmark"}`, "databases", none},
		"database type":      {badDB(`424242`), "databases[1]", databases},
		"database bad id":    {badDB(`{"id":"-zzmark","engine":"mysql"}`), "databases[1].id", databases},
		"database duplicate": {badDB(`{"id":"d","engine":"postgres","image":"zzmark"}`), "databases[1].id", databases},
		"database engine":    {badDB(`{"id":"e","engine":"zzmark"}`), "databases[1].engine", databases},
		"database image":     {badDB(`{"id":"e","engine":"mysql","image":424242}`), "databases[1].image", databases},
		"database port":      {badDB(`{"id":"e","engine":"mysql","port":70000}`), "databases[1].port", databases},
		"database env":       {badDB(`{"id":"e","engine":"mysql","env":"zzmark"}`), "databases[1].env", databases},
		"database env value": {badDB(`{"id":"e","engine":"mysql","env":{"zzmark":424242}}`), "databases[1].env", databases},
		"database env null":  {badDB(`{"id":"e","engine":"mysql","env":{"zzmark":null}}`), "databases[1].env", databases},
	} {
		t.Run(name, func(t *testing.T) {
			got, warnings, out := sfLoad(t, tc.content)
			want := sfDefaults()
			tc.want(&want)
			sfCheck(t, got, want)
			if len(warnings) != 1 || warnings[0].Key != tc.key {
				t.Errorf("warnings = %+v, want one for %q", warnings, tc.key)
			}
			for _, value := range []string{sfMark, "Zzmark", "424242", "70000", "65536", "7201"} {
				if strings.Contains(out, value) {
					t.Errorf("the log quotes %q: %s", value, out)
				}
			}
		})
	}
}

func TestF32_2_projectFileKeepAliveIsForAService(t *testing.T) {
	got, warnings, out := sfLoad(t, `{"actions":[
		{"id":"marked","kind":"service","command":"c","keep_alive":true},
		{"id":"off","kind":"service","command":"c","keep_alive":false},
		{"id":"null","kind":"service","command":"c","keep_alive":null},
		{"id":"job","label":"Job","kind":"task","command":"c","port":1,"keep_alive":true}]}`)
	want := sfDefaults()
	want.Actions = []project.Action{
		{ID: "marked", Kind: "service", Command: "c", KeepAlive: true},
		{ID: "off", Kind: "service", Command: "c"},
		{ID: "null", Kind: "service", Command: "c"},
		// The rest of the task still loads.
		{ID: "job", Label: "Job", Kind: "task", Command: "c", Port: 1},
	}
	sfCheck(t, got, want)
	if wantWarnings := []sfWarning{{"actions[3].keep_alive", "only for a service"}}; !slices.Equal(warnings, wantWarnings) {
		t.Errorf("warnings = %+v, want %+v: %s", warnings, wantWarnings, out)
	}
}

// A task that is dropped for another reason has that one warning only.
func TestF32_2_projectFileDroppedTaskWithKeepAliveWarnsOnce(t *testing.T) {
	got, warnings, _ := sfLoad(t, `{"actions":[{"id":"a","kind":"task","keep_alive":true}]}`)
	sfCheck(t, got, sfDefaults())
	if len(warnings) != 1 || warnings[0].Key != "actions[0].command" {
		t.Errorf("warnings = %+v, want one for the command", warnings)
	}
}

// An action that names a dropped environment is dropped too, so that a damaged protected
// environment is never used as an unprotected one.
func TestF10_B_projectFileActionOfDroppedEnvironmentIsDropped(t *testing.T) {
	got, warnings, _ := sfLoad(t, `{"environments":{"prod":{"protected":true,"min_role":"zzmark"}},
		"actions":[{"id":"a","kind":"task","command":"c","environment":"prod"}]}`)
	want := sfDefaults()
	want.Environments = map[string]project.Environment{}
	sfCheck(t, got, want)
	keys := []string{}
	for _, w := range warnings {
		keys = append(keys, w.Key)
	}
	if !slices.Equal(keys, []string{"environments.prod.min_role", "actions[0].environment"}) {
		t.Errorf("warning keys = %v", keys)
	}
}

func TestF10_B_projectFileUnknownKeysInEntriesWarnAndKeepTheEntry(t *testing.T) {
	got, warnings, out := sfLoad(t, `{"environments":{"prod":{"zzmark":1}},
		"actions":[{"id":"a","kind":"task","command":"c","zzmark":1}],
		"databases":[{"id":"d","engine":"mysql","zzmark":1}]}`)
	want := sfDefaults()
	want.Environments = map[string]project.Environment{"prod": {MinRole: rpc.RoleMember}}
	want.Actions = []project.Action{{ID: "a", Kind: "task", Command: "c"}}
	want.Databases = []project.Database{{ID: "d", Engine: "mysql"}}
	sfCheck(t, got, want)
	wantWarnings := []sfWarning{
		{"environments.prod", "unknown keys"},
		{"actions[0]", "unknown keys"},
		{"databases[0]", "unknown keys"},
	}
	if !slices.Equal(warnings, wantWarnings) {
		t.Errorf("warnings = %+v, want %+v", warnings, wantWarnings)
	}
	if strings.Contains(out, sfMark) {
		t.Errorf("the log quotes the file: %s", out)
	}
}

func TestF10_B_projectFileMinRoleDefaultsFollowProtected(t *testing.T) {
	got, warnings, out := sfLoad(t, `{"environments":{
		"open":{}, "guarded":{"protected":true}, "lowered":{"protected":true,"min_role":"member"},
		"raised":{"min_role":"owner"}, "watched":{"min_role":"viewer"}}}`)
	if len(warnings) != 0 {
		t.Errorf("warnings: %s", out)
	}
	want := sfDefaults()
	want.Environments = map[string]project.Environment{
		"open":    {MinRole: rpc.RoleMember},
		"guarded": {Protected: true, MinRole: rpc.RoleAdmin},
		"lowered": {Protected: true, MinRole: rpc.RoleMember},
		"raised":  {MinRole: rpc.RoleOwner},
		"watched": {MinRole: rpc.RoleViewer},
	}
	sfCheck(t, got, want)
}

func TestF10_B_projectFileBoundsAreInclusive(t *testing.T) {
	id := "a" + strings.Repeat("-", 63)
	for _, seconds := range []int{10, 7200} {
		got, warnings, out := sfLoad(t, fmt.Sprintf(`{"check_timeout_s":%d,"actions":[
			{"id":%q,"kind":"task","command":"c","port":1},
			{"id":"b","kind":"service","command":"c","port":65535}]}`, seconds, id))
		if len(warnings) != 0 {
			t.Errorf("warnings: %s", out)
		}
		want := sfDefaults()
		want.CheckTimeout = time.Duration(seconds) * time.Second
		want.Actions = []project.Action{
			{ID: id, Kind: "task", Command: "c", Port: 1},
			{ID: "b", Kind: "service", Command: "c", Port: 65535},
		}
		sfCheck(t, got, want)
	}

	got, warnings, _ := sfLoad(t, fmt.Sprintf(`{"actions":[{"id":%q,"kind":"task","command":"c"}]}`, id+"b"))
	if len(got.Actions) != 0 || len(warnings) != 1 || warnings[0].Key != "actions[0].id" {
		t.Errorf("65 character id: %d actions, warnings %+v", len(got.Actions), warnings)
	}
}

func TestF10_B_projectFileEntriesOverTheLimitAreDropped(t *testing.T) {
	join := func(n int, format string) string {
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf(format, i)
		}
		return strings.Join(items, ",")
	}
	for name, tc := range map[string]struct {
		key, format, wrap string
		limit             int
		count             func(project.Settings) int
	}{
		"actions": {"actions", `{"id":"a%d","kind":"task","command":"c"}`, `[%s]`, 200,
			func(s project.Settings) int { return len(s.Actions) }},
		"environments": {"environments", `"e%03d":{}`, `{%s}`, 50,
			func(s project.Settings) int { return len(s.Environments) }},
		"databases": {"databases", `{"id":"d%d","engine":"postgres"}`, `[%s]`, 20,
			func(s project.Settings) int { return len(s.Databases) }},
		"env_globs": {"env_globs", `"g%d"`, `[%s]`, 100,
			func(s project.Settings) int { return len(s.EnvGlobs) }},
		"worktree_include": {"worktree_include", `"g%d"`, `[%s]`, 100,
			func(s project.Settings) int { return len(s.WorktreeInclude) }},
	} {
		t.Run(name, func(t *testing.T) {
			for _, n := range []int{tc.limit, tc.limit + 1} {
				got, warnings, out := sfLoad(t, fmt.Sprintf(`{%q:`+tc.wrap+`}`, tc.key, join(n, tc.format)))
				if c := tc.count(got); c != tc.limit {
					t.Errorf("%d entries in, %d loaded, want %d", n, c, tc.limit)
				}
				var want []sfWarning
				if n > tc.limit {
					want = []sfWarning{{tc.key, "too many entries"}}
				}
				if !slices.Equal(warnings, want) {
					t.Errorf("%d entries: warnings %s", n, out)
				}
			}
		})
	}
}

func TestF10_B_projectFileGlobsMustStayInTheProject(t *testing.T) {
	for name, glob := range map[string]string{
		"empty":         `""`,
		"absolute":      `"/zzmark"`,
		"parent":        `"../zzmark"`,
		"inner parent":  `"a/../zzmark"`,
		"backslash":     `"\\zzmark"`,
		"escaped dots":  `"\\.\\./zzmark"`,
		"drive":         `"C:/zzmark"`,
		"bad pattern":   `"zzmark["`,
		"bad after any": `"*zzmark["`,
		"not a string":  `424242`,
		"null":          `null`,
	} {
		for _, key := range []string{"env_globs", "worktree_include"} {
			t.Run(name+" "+key, func(t *testing.T) {
				got, warnings, out := sfLoad(t, fmt.Sprintf(`{%q:["config/*.env",%s,".env.?"]}`, key, glob))
				want := sfDefaults()
				kept := []string{"config/*.env", ".env.?"}
				if key == "env_globs" {
					want.EnvGlobs = kept
				} else {
					want.WorktreeInclude = kept
				}
				sfCheck(t, got, want)
				if len(warnings) != 1 || warnings[0].Key != key+"[1]" {
					t.Errorf("warnings = %+v, want one for %s[1]", warnings, key)
				}
				if strings.Contains(out, sfMark) || strings.Contains(out, "424242") {
					t.Errorf("the log quotes the file: %s", out)
				}
			})
		}
	}
}

func TestF10_B_projectFileMissingGivesDefaultsSilently(t *testing.T) {
	got, warnings, out := sfLoadDir(t, t.TempDir())
	sfCheck(t, got, sfDefaults())
	if len(warnings) != 0 {
		t.Errorf("warnings: %s", out)
	}
}

func TestF10_B_projectFileInvalidGivesDefaultsWithOneWarning(t *testing.T) {
	for name, content := range map[string]string{
		"syntax":     `{"shell":"zzmark",,`,
		"not object": `["zzmark"]`,
		"too large":  `{"shell":"zzmark"}` + strings.Repeat(" ", 1<<20),
	} {
		t.Run(name, func(t *testing.T) {
			got, warnings, out := sfLoad(t, content)
			sfCheck(t, got, sfDefaults())
			if len(warnings) != 1 {
				t.Errorf("%d warnings, want 1", len(warnings))
			}
			if strings.Contains(out, sfMark) {
				t.Errorf("the log quotes the file: %s", out)
			}
		})
	}
}

func TestF10_B_projectFileSymlinkOutOfProjectRefused(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside.json")
	mustWrite(t, outside, `{"shell":"zzmark"}`, 0o644)
	for name, target := range map[string]string{
		"absolute": outside,
		"relative": filepath.Join("..", "outside.json"),
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(base, name)
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.Symlink(target, filepath.Join(dir, brand.ProjectFile)); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			got, warnings, out := sfLoadDir(t, dir)
			sfCheck(t, got, sfDefaults())
			if len(warnings) != 1 {
				t.Errorf("%d warnings, want 1: %s", len(warnings), out)
			}
			if strings.Contains(out, sfMark) {
				t.Errorf("the log quotes the file: %s", out)
			}
		})
	}
}
