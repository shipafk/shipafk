package fs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ofs "github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
)

// frameMax is the largest control-frame payload (SPEC 6.1, rpc maxMessage): every answer
// of the fs read methods must fit one frame.
const frameMax = 65514

var (
	projA = "01J" + strings.Repeat("A", 23)
	projB = "01J" + strings.Repeat("B", 23)
	projZ = "01J" + strings.Repeat("Z", 23) // no such project
)

const (
	sessA    = "11111111-1111-4111-8111-111111111111" // session of projA, worktree e.sess
	sessB    = "22222222-2222-4222-9222-222222222222" // session of projB
	sessNone = "99999999-9999-4999-a999-999999999999" // no such session
)

// t0ms is the fixture mtime in milliseconds.
const t0ms int64 = 1765000000123

type principal struct {
	role   rpc.Role
	member string
	access map[string]bool
}

func (p *principal) Pairing() bool                   { return false }
func (p *principal) Role() rpc.Role                  { return p.role }
func (p *principal) Revoked() bool                   { return false }
func (p *principal) MemberID() string                { return p.member }
func (p *principal) DeviceID() string                { return "dev-" + p.member }
func (p *principal) HasProjectAccess(id string) bool { return p.access[id] }

// env is one files service behind the real router with fake project and session
// resolvers. All fixture folders live under base: main (projA main), sess (sessA), other
// (projB main and sessB), outside (no root) and data (the daemon's data directory).
type env struct {
	t       *testing.T
	router  *rpc.Router
	secrets *testkit.Secrets
	logs    *testkit.Capture
	base    string
	main    string
	sess    string
	other   string
	outside string
	data    string
	roots   map[[2]string]string // (project, root) -> dir, read per call
	sessOf  map[string]string    // session -> project, read per call
	who     map[string]*principal
	n       int
}

// members: owner, admin, alice (member with access to projA), vera (viewer with access to
// projA), carol (member without access rows).
func newEnv(t *testing.T) *env {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{
		t: t, base: base,
		main: filepath.Join(base, "main"), sess: filepath.Join(base, "sess"),
		other: filepath.Join(base, "other"), outside: filepath.Join(base, "outside"),
		data: filepath.Join(base, "data"),
	}
	for _, d := range []string{e.main, e.sess, e.other, e.outside, e.data} {
		mkdir(t, d)
	}
	e.roots = map[[2]string]string{
		{projA, "main"}: e.main, {projA, sessA}: e.sess,
		{projB, "main"}: e.other, {projB, sessB}: e.other,
	}
	e.sessOf = map[string]string{sessA: projA, sessB: projB}
	e.who = map[string]*principal{
		"owner": {role: rpc.RoleOwner, member: "m-owner"},
		"admin": {role: rpc.RoleAdmin, member: "m-admin"},
		"alice": {role: rpc.RoleMember, member: "m-alice", access: map[string]bool{projA: true}},
		"vera":  {role: rpc.RoleViewer, member: "m-vera", access: map[string]bool{projA: true}},
		"carol": {role: rpc.RoleMember, member: "m-carol"},
	}
	e.secrets = testkit.NewSecrets()
	e.logs = e.secrets.NewCapture()
	// No full path of the fixture and nothing from outside the roots may reach a log.
	e.secrets.Add(t, "fixture base path", base)
	t.Cleanup(func() { e.logs.AssertNoSecrets(t) })
	e.router = rpc.NewRouter(e.logs.Logger())
	e.router.SetResolver("project_id", func(_ context.Context, id string) (rpc.Target, error) {
		if id != projA && id != projB {
			return rpc.Target{}, errors.New("no such project")
		}
		return rpc.Target{ProjectID: id}, nil
	})
	e.router.SetResolver("session_id", func(_ context.Context, id string) (rpc.Target, error) {
		p, ok := e.sessOf[id]
		if !ok {
			return rpc.Target{}, errors.New("no such session")
		}
		return rpc.Target{ProjectID: p, SessionID: id}, nil
	})
	return e
}

// start builds the files service on the current PATH (rg is looked up there) and registers
// it on the router.
func (e *env) start() *env {
	e.t.Helper()
	svc, err := ofs.New(ofs.Config{
		Roots: func(_ context.Context, projectID, root string) (string, error) {
			d, ok := e.roots[[2]string{projectID, root}]
			if !ok {
				return "", errors.New("no such root")
			}
			return d, nil
		},
		DataDir: e.data,
		Logger:  e.logs.Logger(),
	})
	if err != nil {
		e.t.Fatalf("fs.New: %v", err)
	}
	svc.Register(e.router)
	return e
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Code string `json:"code"`
	} `json:"data"`
}

type answer struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
	raw    []byte
}

// call sends one request through the router. Every answer must fit one frame.
func (e *env) call(who, method string, params any) answer {
	e.t.Helper()
	p, ok := e.who[who]
	if !ok {
		e.t.Fatalf("unknown member %q", who)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		e.t.Fatalf("marshal params: %v", err)
	}
	e.n++
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, e.n, method, raw)
	out := e.router.Serve(context.Background(), p, []byte(msg))
	if len(out) > frameMax {
		e.t.Errorf("%s answer is %d bytes, more than one frame (%d)", method, len(out), frameMax)
	}
	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		e.t.Fatalf("%s answer is not JSON: %v", method, err)
	}
	a.raw = out
	return a
}

func (e *env) ok(who, method string, params any) json.RawMessage {
	e.t.Helper()
	a := e.call(who, method, params)
	if a.Error != nil {
		e.t.Fatalf("%s as %s: error %q %q", method, who, a.Error.Data.Code, a.Error.Message)
	}
	return a.Result
}

func (e *env) fail(who, method string, params any, wantCode string) answer {
	e.t.Helper()
	a := e.call(who, method, params)
	if a.Error == nil {
		e.t.Fatalf("%s as %s: succeeded, want %s", method, who, wantCode)
	}
	if a.Error.Data.Code != wantCode {
		e.t.Fatalf("%s as %s: error %q, want %q", method, who, a.Error.Data.Code, wantCode)
	}
	return a
}

type entry struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
}

type listResult struct {
	Entries    []entry `json:"entries"`
	Truncated  bool    `json:"truncated"`
	NextCursor *string `json:"next_cursor"`
}

// listAll follows next_cursor until the last page; it returns every entry and the last page.
func (e *env) listAll(who, project, root, path string) ([]entry, listResult) {
	e.t.Helper()
	var all []entry
	params := map[string]any{"project_id": project, "root": root, "path": path}
	for page := 0; ; page++ {
		if page > 200 {
			e.t.Fatalf("fs.list did not end after 200 pages")
		}
		var r listResult
		decode(e.t, e.ok(who, "fs.list", params), &r)
		all = append(all, r.Entries...)
		if r.NextCursor == nil {
			return all, r
		}
		if *r.NextCursor == "" {
			e.t.Fatalf("fs.list next_cursor is empty")
		}
		params["cursor"] = *r.NextCursor
	}
}

func names(es []entry) []string {
	out := make([]string, len(es))
	for i, x := range es {
		out[i] = x.Name
	}
	return out
}

type readResult struct {
	Encoding *string `json:"encoding"`
	Content  *string `json:"content"`
	Etag     string  `json:"etag"`
	Blob     *string `json:"blob"`
	Size     *int64  `json:"size"`
}

func (e *env) read(who, project, root, path string) readResult {
	e.t.Helper()
	var r readResult
	decode(e.t, e.ok(who, "fs.read", map[string]any{"project_id": project, "root": root, "path": path}), &r)
	return r
}

type match struct {
	Path string  `json:"path"`
	Line *int    `json:"line,omitempty"`
	Text *string `json:"text,omitempty"`
}

type searchResult struct {
	Matches    []match `json:"matches"`
	NextCursor *string `json:"next_cursor"`
}

// searchAll follows next_cursor and returns every match.
func (e *env) searchAll(who, project, root, query, mode string, limit int) []match {
	e.t.Helper()
	var all []match
	params := map[string]any{"project_id": project, "root": root, "query": query, "mode": mode, "limit": limit}
	for page := 0; ; page++ {
		if page > 200 {
			e.t.Fatalf("fs.search did not end after 200 pages")
		}
		var r searchResult
		decode(e.t, e.ok(who, "fs.search", params), &r)
		all = append(all, r.Matches...)
		if r.NextCursor == nil {
			return all
		}
		params["cursor"] = *r.NextCursor
	}
}

func paths(ms []match) []string {
	var out []string
	for _, m := range ms {
		if !slices.Contains(out, m.Path) {
			out = append(out, m.Path)
		}
	}
	return out
}

func decode(t *testing.T, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("result does not decode: %v", err)
	}
}

func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// write creates path (and its folders) with content and the fixture mtime t0ms.
func write(t *testing.T, path, content string) {
	t.Helper()
	mkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mt := time.UnixMilli(t0ms)
	if err := os.Chtimes(path, mt, mt); err != nil {
		t.Fatal(err)
	}
}

// emptyPath puts only an empty folder on PATH, so rg is not installed.
func emptyPath(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

// secretFixture writes the FS-SECRETS files into dir: .env, .env.local, sub/.env and
// .git/config each hold "needle" and a registered secret value; ok.txt holds "needle".
func (e *env) secretFixture(dir string) {
	e.t.Helper()
	val := e.secrets.Add(e.t, "env value", "s3cr3t-"+strings.Repeat("q", 24))
	for _, p := range []string{".env", ".env.local", "sub/.env", ".git/config"} {
		write(e.t, filepath.Join(dir, filepath.FromSlash(p)), "needle KEY="+val+"\n")
	}
	write(e.t, filepath.Join(dir, "ok.txt"), "needle here\n")
	write(e.t, filepath.Join(dir, "sub", "plain.txt"), "nothing\n")
}

var secretPaths = []string{".env", ".env.local", "sub/.env", ".git/config"}
