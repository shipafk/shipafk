//go:build integration

package security_test

// Where the server connects to. outboundTable names every source file of internal and cmd
// that can open a connection, and where that connection goes. A scan of the sources fails
// when a file that is not in the table gets one of the means to open a connection, and when a
// row has none left. A new row is a decision: the outbound line of the security checklist
// names the places a server may connect to, and a new place changes that line first.
//
// The scan looks at what a file takes from the packages that dial (outboundRules). It does not
// follow a client or a dial function that another file of the same package has made.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/hosted"
	"github.com/shipafk/shipafk/internal/platform"
)

// Where a connection goes.
const (
	outboundRelays  = "the configured relays"
	outboundPush    = "the push gateway"
	outboundRelease = "the release host"
	outboundCA      = "the certificate authority"
	outboundControl = "the control plane"
	outboundUser    = "an address that the user set"
	outboundLocal   = "this machine only"
	outboundServer  = "a server, from the side of the app"
)

// The program a file works for.
const (
	outboundDaemon = "the server"
	outboundRelay  = "the relay program"
	outboundCLI    = "the command line"
	outboundClient = "the Go client of the tests"
)

type outboundRow struct {
	to, program, why string
	// proofs are the tests, as file:function, that show the connection is made only in its
	// mode.
	proofs []string
}

var outboundTable = map[string]outboundRow{
	"internal/daemon/wire_update.go": {to: outboundRelease, program: outboundDaemon,
		why:    "the HTTP client of the updater",
		proofs: []string{"internal/update/handlers_test.go:TestF05_B_updateCheckDisabledByConfig"}},
	"internal/update/discover.go": {to: outboundRelease, program: outboundDaemon,
		why:    "the update check and the download of a release",
		proofs: []string{"internal/update/handlers_test.go:TestF05_B_updateCheckDisabledByConfig"}},

	"internal/db/connections.go": {to: outboundUser, program: outboundDaemon,
		why: "the test of a database connection that a member saved"},
	"internal/db/engine.go": {to: outboundUser, program: outboundDaemon,
		why: "queries on a database connection that a member saved"},
	"internal/db/handlers.go": {to: outboundUser, program: outboundDaemon,
		why: "the table view of a database connection that a member saved"},
	"internal/db/local.go": {to: outboundLocal, program: outboundDaemon,
		why: "the databases that the server runs in containers on the loopback address"},

	"internal/hosted/bootstrap.go": {to: outboundControl, program: outboundDaemon,
		why:    "the first contact of a hosted workspace",
		proofs: []string{
			"internal/hosted/bootstrap_test.go:TestF32_notHostedMakesNoRequest",
			"test/security/outbound_test.go:TestOutbound_aHostedServerWithoutACredentialMakesNoRequest",
		}},
	"internal/hosted/report.go": {to: outboundControl, program: outboundDaemon,
		why:    "the reports of a hosted workspace, to the address the first contact stored",
		proofs: []string{
			"internal/hosted/packages_test.go:TestF32_aServerThatIsNotHostedReadsNoFileAndReportsNothing",
			"internal/hosted/report_test.go:TestF32_noRequestWithoutAnHTTPSControlAddress",
		}},

	"internal/platform/local_unix.go": {to: outboundLocal, program: outboundDaemon,
		why: "the unix sockets of the command line and the hooks"},
	"internal/preview/tunnel.go": {to: outboundLocal, program: outboundDaemon,
		why: "a preview tunnel to a port on the loopback address"},
	"internal/service/supervise.go": {to: outboundLocal, program: outboundDaemon,
		why: "the look whether a service listens on its port"},

	"internal/push/notifier.go": {to: outboundPush, program: outboundDaemon,
		why: "notifications and the removal of registrations"},

	"internal/transport/direct/direct.go": {to: outboundCA, program: outboundDaemon,
		why:    "the automatic certificate of direct mode",
		proofs: []string{
			"internal/transport/direct/direct_test.go:TestF04_A1_autocertEmptyDirectoryMeansLetsEncrypt",
			"internal/transport/direct/modes_test.go:TestF04_A1_domainWithCertFilesUsesFilesNotACME",
			"internal/transport/direct/modes_test.go:TestF04_A1_behindProxyWithDomainHasNoTLSAndNoACME",
			"test/harness/harness_test.go:TestHarness_RelayPathDaemonListensOnNoPort",
		}},

	"internal/transport/relayclient/relayclient.go": {to: outboundRelays, program: outboundDaemon,
		why: "the control socket and the pipes of each relay"},
	"internal/status/doctor/doctor.go": {to: outboundRelays, program: outboundCLI,
		why: "the relay check of doctor asks each configured relay for its health"},

	"internal/transport/relay/report.go": {to: outboundControl, program: outboundRelay,
		why: "the traffic report, only with a control address and a token"},

	"internal/transport/client/client.go": {to: outboundServer, program: outboundClient,
		why: "the plain dial of a server URL"},
	"internal/transport/client/endpoint.go": {to: outboundServer, program: outboundClient,
		why: "the dial of a direct endpoint"},
	"internal/transport/client/relay.go": {to: outboundServer, program: outboundClient,
		why: "the dial of a server through its relay"},
	"internal/transport/conn/ws.go": {to: outboundServer, program: outboundClient,
		why: "the WebSocket dial that the Go client uses"},
}

// outboundRule is what a file must not take from a package without a row: HTTP clients and
// transports, dialers, dial functions, WebSocket dials and the automatic certificate.
type outboundRule struct {
	name  string // the name of the package when the import gives none
	takes []string
}

// outboundRules is keyed by import path. A key that starts with a slash is a package of this
// module and matches the end of the path.
var outboundRules = map[string]outboundRule{
	"net/http": {"http", []string{"Client", "Transport", "DefaultClient", "DefaultTransport",
		"Get", "Head", "Post", "PostForm"}},
	"net/http/httputil": {"httputil", []string{"ReverseProxy", "NewSingleHostReverseProxy"}},
	"net": {"net", []string{"Dial", "DialTimeout", "DialTCP", "DialUDP", "DialIP", "DialUnix",
		"Dialer"}},
	"crypto/tls":                        {"tls", []string{"Dial", "DialWithDialer", "Dialer"}},
	"net/smtp":                          {"smtp", []string{"Dial", "SendMail"}},
	"database/sql":                      {"sql", []string{"Open"}},
	"github.com/coder/websocket":        {"websocket", []string{"Dial"}},
	"golang.org/x/crypto/acme":          {"acme", []string{"Client"}},
	"golang.org/x/crypto/acme/autocert": {"autocert", []string{"Manager"}},
	"github.com/jackc/pgx/v5":           {"pgx", []string{"Connect", "ConnectConfig", "ConnectWithOptions"}},
	"github.com/jackc/pgx/v5/pgconn":    {"pgconn", []string{"Connect", "ConnectConfig", "ConnectWithOptions"}},
	"github.com/jackc/pgx/v5/pgxpool":   {"pgxpool", []string{"New", "NewWithConfig"}},
	"github.com/go-sql-driver/mysql":    {"mysql", []string{"NewConnector"}},
	"/internal/transport/conn":          {"conn", []string{"Dial"}},
	"/internal/transport/relayclient":   {"relayclient", []string{"Dial"}},
}

func outboundRuleFor(path string) (outboundRule, bool) {
	if r, ok := outboundRules[path]; ok {
		return r, true
	}
	for key, r := range outboundRules {
		if strings.HasPrefix(key, "/") && strings.HasSuffix(path, key) {
			return r, true
		}
	}
	return outboundRule{}, false
}

// outboundFinds is what f takes of outboundRules, as "path.Name", sorted. It goes by the
// import path, so a renamed import is found too.
func outboundFinds(t *testing.T, f *ast.File) []string {
	t.Helper()
	paths, rules := map[string]string{}, map[string]outboundRule{}
	var found []string
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		rule, ok := outboundRuleFor(path)
		if !ok {
			continue
		}
		name := rule.name
		if imp.Name != nil {
			name = imp.Name.Name
		}
		switch name {
		case "_":
		case ".": // the uses cannot be told apart from the file's own names
			found = append(found, path+" (dot import)")
		default:
			paths[name], rules[name] = path, rule
		}
	}
	embedded := map[*ast.SelectorExpr]bool{} // sql.Open of the database file
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Open" && len(n.Args) > 0 {
				if lit, ok := n.Args[0].(*ast.BasicLit); ok && lit.Value == `"sqlite"` {
					embedded[sel] = true
				}
			}
		case *ast.SelectorExpr:
			id, ok := n.X.(*ast.Ident)
			if !ok {
				return true
			}
			path, ok := paths[id.Name]
			if !ok || !slices.Contains(rules[id.Name].takes, n.Sel.Name) {
				return true
			}
			if path == "database/sql" && embedded[n] {
				return true
			}
			found = append(found, path+"."+n.Sel.Name)
		}
		return true
	})
	slices.Sort(found)
	return slices.Compact(found)
}

// outboundSources parses every source file of internal and cmd, keyed by its path below the
// repository with slashes. Tests and the packages of test helpers are left out.
func outboundSources(t *testing.T) map[string]*ast.File {
	t.Helper()
	root := filepath.Join("..", "..")
	out := map[string]*ast.File{}
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if d.Name() == "testdata" || slices.Contains(outboundHelpers, rel) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			out[rel] = f
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(out) == 0 {
		t.Fatal("no source was read")
	}
	return out
}

// outboundHelpers are the packages that only tests import.
var outboundHelpers = []string{"internal/testkit", "internal/push/pushtest"}

func TestOutbound_theScanFindsAConnection(t *testing.T) {
	for name, tc := range map[string]struct {
		src  string
		want []string
	}{
		"an HTTP client": {`import "net/http"
			var c = &http.Client{}`, []string{"net/http.Client"}},
		"a renamed import": {`import web "net/http"
			func f() { web.Get("") }`, []string{"net/http.Get"}},
		"a renamed dialer": {`import n "net"
			func f() { var d n.Dialer; _ = d }`, []string{"net.Dialer"}},
		"a renamed WebSocket dial": {`import ws "github.com/coder/websocket"
			func f() { ws.Dial(nil, "", nil) }`, []string{"github.com/coder/websocket.Dial"}},
		"an automatic certificate": {`import certs "golang.org/x/crypto/acme/autocert"
			var m = &certs.Manager{}`, []string{"golang.org/x/crypto/acme/autocert.Manager"}},
		"a path with a version": {`import "github.com/jackc/pgx/v5"
			func f() { pgx.Connect(nil, "") }`, []string{"github.com/jackc/pgx/v5.Connect"}},
		"a dial of this module": {`import c "example.invalid/m/internal/transport/conn"
			func f() { c.Dial(nil, "", nil) }`, []string{"example.invalid/m/internal/transport/conn.Dial"}},
		"a network database": {`import "database/sql"
			func f() { sql.Open("mysql", "") }`, []string{"database/sql.Open"}},
		"a dot import": {`import . "net"
			func f() { Dial("tcp", "") }`, []string{"net (dot import)"}},
		"a file that only serves": {`import (
				"crypto/tls"
				"database/sql"
				"net"
				"net/http"

				"github.com/coder/websocket"
			)
			func f(w http.ResponseWriter, r *http.Request) {
				l, _ := net.Listen("tcp", "")
				_ = (&http.Server{}).Serve(tls.NewListener(l, &tls.Config{}))
				_, _ = websocket.Accept(w, r, nil)
				_, _ = sql.Open("sqlite", "")
			}`, nil},
		"a name that is no package": {`func f() { _ = http.Client }`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), "sample.go", "package sample\n"+tc.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := outboundFinds(t, f); !slices.Equal(got, tc.want) {
				t.Errorf("found %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOutbound_theSourcesAndTheTableAgree(t *testing.T) {
	sources := outboundSources(t)
	for path, f := range sources {
		found := outboundFinds(t, f)
		if _, listed := outboundTable[path]; !listed && len(found) > 0 {
			t.Errorf("%s can open a connection (%s) and has no row in the table", path, strings.Join(found, ", "))
		}
	}
	for path, row := range outboundTable {
		f, ok := sources[path]
		if !ok {
			t.Errorf("%s has a row and is no source file", path)
			continue
		}
		if len(outboundFinds(t, f)) == 0 {
			t.Errorf("%s has a row and nothing in it opens a connection", path)
		}
		if row.to == "" || row.program == "" || row.why == "" {
			t.Errorf("%s: the row needs a destination, a program and a reason", path)
		}
	}
}

// A row that names a program other than the server stays true only while the server does not
// import that package.
func TestOutbound_otherProgramsAreNotPartOfTheServer(t *testing.T) {
	allowed := map[string][]string{ // package: the folders that may import it
		"internal/transport/client": {"internal/transport/client"},
		"internal/transport/relay":  {"internal/transport/relay", "cmd/relay"},
	}
	for _, helper := range outboundHelpers {
		allowed[helper] = nil
	}
	for path, f := range outboundSources(t) {
		dir := path[:strings.LastIndexByte(path, '/')]
		for _, imp := range f.Imports {
			imported, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			for pkg, from := range allowed {
				if strings.HasSuffix(imported, "/"+pkg) && !slices.Contains(from, dir) {
					t.Errorf("%s imports %s, so the rows of that package no longer hold", path, pkg)
				}
			}
		}
	}
}

func TestOutbound_theProofsThatARowNamesExist(t *testing.T) {
	for path, row := range outboundTable {
		for _, proof := range row.proofs {
			file, name, ok := strings.Cut(proof, ":")
			if !ok {
				t.Errorf("%s: %q is not file:function", path, proof)
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "..", filepath.FromSlash(file)), nil, 0)
			if err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			if !slices.ContainsFunc(f.Decls, func(d ast.Decl) bool {
				fn, ok := d.(*ast.FuncDecl)
				return ok && fn.Name.Name == name
			}) {
				t.Errorf("%s: %s has no test %s", path, file, name)
			}
		}
	}
}

// ---- only in its mode ----

const outboundWait = 30 * time.Second

type outboundKey []byte

func (k outboundKey) MasterKey() ([]byte, error) { return slices.Clone([]byte(k)), nil }

func outboundModule(t *testing.T, name string) daemon.Module {
	t.Helper()
	for _, m := range daemon.Registered() {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("the %s module is not registered", name)
	return daemon.Module{}
}

// A hosted server that was started with an address of the control plane and no token has no
// credential: it asks nothing and keeps no address for later reports.
func TestOutbound_aHostedServerWithoutACredentialMakesNoRequest(t *testing.T) {
	var requests atomic.Int32
	control := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	t.Cleanup(control.Close)

	key := make(outboundKey, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	before, err := platform.CurrentMasterKeyProvider()
	if err != nil {
		before = nil
	}
	platform.RegisterMasterKeyProvider(key)
	t.Cleanup(func() { platform.RegisterMasterKeyProvider(before) })

	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	l := platform.Layout{
		Data: dir, DB: filepath.Join(dir, brand.DatabaseFile), Run: filepath.Join(dir, "run"),
		Logs: logs, Log: filepath.Join(logs, brand.LogFile),
		Config: filepath.Join(dir, "config.json"), Keys: filepath.Join(dir, "keys"),
	}
	if err := os.WriteFile(l.Config, []byte(`{"hosted": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hosted.EnvBootstrapToken, "")
	t.Setenv(hosted.EnvControlURL, control.URL)

	var db *sql.DB
	ready := make(chan struct{})
	mods := []daemon.Module{
		outboundModule(t, "hosted-env"), outboundModule(t, "core"), outboundModule(t, "audit"), outboundModule(t, "member"),
		{Name: "outbound-transport", Order: daemon.OrderHosted - 1, Init: func(d *daemon.Deps) error {
			// It trusts the server above, so a request would arrive and be counted.
			return daemon.Provide[hosted.Transport](d, control.Client().Transport)
		}},
		outboundModule(t, "hosted"),
		{Name: "outbound-ready", Order: 1 << 30, Init: func(d *daemon.Deps) error {
			db, _ = daemon.Lookup[*sql.DB](d)
			close(ready)
			return nil
		}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- daemon.Run(ctx, daemon.Options{Layout: l, Geteuid: func() int { return 1000 }}, mods)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the daemon did not start: %v", err)
	case <-time.After(outboundWait):
		t.Fatal("the daemon did not start in time")
	}

	var stored int
	if err := db.QueryRow(`SELECT count(*) FROM meta WHERE key = ?`, hosted.MetaControlURL).Scan(&stored); err != nil {
		t.Error(err)
	}
	if stored != 0 {
		t.Error("an address of the control plane was stored without a credential")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("daemon stop: %v", err)
		}
	case <-time.After(outboundWait):
		t.Fatal("the daemon did not stop in time")
	}
	// The daemon has stopped, and with it any request it had started.
	if n := requests.Load(); n != 0 {
		t.Errorf("%d requests, want none", n)
	}
}
