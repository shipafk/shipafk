package brand_test

// Helpers for the F-01 core tests. The product name and slug are read from
// product/product.json at run time: no test may write them as literals.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// root is the core repo root: this package lives at internal/brand.
var root = func() string {
	p, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		panic(err)
	}
	return p
}()

// The files `make product` generates in core (A-05, and the installers and README of S03b).
var coreOutputs = []string{
	"internal/brand/brand_gen.go", "LICENSE", "CLA.md",
	"install/install.sh", "install/install.ps1", "README.md",
}

// devEntity is the D-24 / A-06 text printed while legal_entity is null.
const devEntity = "Legal entity not set (development build)"

// devModule is the development module path that make rename replaces (D-20, D-46).
// Built from two pieces: the tracked-file scan below searches for the whole string,
// so it must not appear whole in any test file.
const devModule = "example.invalid" + "/core"

var (
	toolDir string
	toolMu  sync.Mutex
	tools   = map[string]string{}
)

func TestMain(m *testing.M) {
	d, err := os.MkdirTemp("", "f01tools")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	toolDir = d
	code := m.Run()
	os.RemoveAll(d)
	os.Exit(code)
}

// gitEnv keeps git in temp copies independent of the user's configuration.
var gitEnv = []string{
	"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
	"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
	"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
}

// sh runs a command in dir and returns its combined output.
func sh(dir string, name string, args ...string) (string, error) {
	return shEnv(dir, nil, name, args...)
}

func shEnv(dir string, env []string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), gitEnv...), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// mustPass fails unless the command ran and exited 0.
func mustPass(t *testing.T, what, out string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: want exit 0, got %v\n%s", what, err, out)
	}
}

// mustFail fails unless the command ran and exited non-zero. A command that could
// not start does not count.
func mustFail(t *testing.T, what, out string, err error) {
	t.Helper()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("%s: want a non-zero exit, got err=%v\n%s", what, err, out)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := sh(dir, "git", args...)
	mustPass(t, "git "+strings.Join(args, " "), out, err)
	return out
}

// tool builds a Go package of the product module once and returns the binary path.
func tool(t *testing.T, pkg string) string {
	t.Helper()
	toolMu.Lock()
	defer toolMu.Unlock()
	if p, ok := tools[pkg]; ok {
		return p
	}
	out := filepath.Join(toolDir, filepath.Base(pkg))
	o, err := sh(root, "go", "build", "-o", out, pkg)
	mustPass(t, "go build "+pkg, o, err)
	tools[pkg] = out
	return out
}

// newCopy copies the core working tree to a temp dir without any .git entry (the
// product submodule's .git file included), then commits it in a fresh repo so that
// `git diff --exit-code` works there. The copy is a clean tree.
func newCopy(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." {
			return err
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type()&fs.ModeSymlink != 0:
			l, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(l, target)
		default:
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, info.Mode().Perm())
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	git(t, dst, "init", "-q")
	git(t, dst, "add", "-A")
	git(t, dst, "-c", "commit.gpgsign=false", "commit", "-q", "-m", "copy")
	return dst
}

func commitAll(t *testing.T, dir string) {
	t.Helper()
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "commit.gpgsign=false", "commit", "-q", "-m", "change")
}

func readFile(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// prod is the part of product.json the core outputs depend on.
type prod struct {
	Name, Slug, Tagline string
	Domain              *string
	LegalEntity         *string `json:"legal_entity"`
	SupportEmail        *string `json:"support_email"`
	SecurityEmail       *string `json:"security_email"`
	ReleasePublicKey    *string `json:"release_public_key"`
	Identifiers         struct {
		URLScheme *string `json:"url_scheme"`
		GoModule  *string `json:"go_module"`
		GitHubOrg *string `json:"github_org"`
	}
	Hosts         struct{ Relay, Push string }
	SelfHostRelay struct {
		FreeGBMonth  int `json:"free_gb_month"`
		ThrottleKbps int `json:"throttle_kbps"`
	} `json:"self_host_relay"`
}

func loadProd(t *testing.T, dir string) prod {
	t.Helper()
	var p prod
	if err := json.Unmarshal([]byte(readFile(t, dir, "product/product.json")), &p); err != nil {
		t.Fatal(err)
	}
	if p.Name == "" || p.Slug == "" {
		t.Fatal("product/product.json has no name or slug")
	}
	return p
}

// editProduct rewrites dir/product/product.json through f. Numbers keep their text.
func editProduct(t *testing.T, dir string, f func(m map[string]any)) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(readFile(t, dir, "product/product.json")))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	f(m)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "product/product.json", buf.String())
}

// entity is the legal-entity text the LICENSE and CLA must carry.
func (p prod) entity() string {
	if p.LegalEntity != nil {
		return *p.LegalEntity
	}
	return devEntity
}

// derive returns the Go constants brand_gen.go must hold: the D-19 table, with the
// A-06 development values for nulls.
func derive(p prod) map[string]string {
	or := func(v *string, d string) string {
		if v != nil {
			return *v
		}
		return d
	}
	domain := or(p.Domain, "example.invalid")
	labels := strings.Split(domain, ".")
	slices.Reverse(labels)
	pipe := `\\.\pipe\` + p.Slug
	org := or(p.Identifiers.GitHubOrg, "example-invalid")
	return map[string]string{
		"Name":           p.Name,
		"Slug":           p.Slug,
		"Tagline":        p.Tagline,
		"Domain":         domain,
		"SupportEmail":   or(p.SupportEmail, "support@"+domain),
		"SecurityEmail":  or(p.SecurityEmail, "security@"+domain),
		"DaemonBinary":   p.Slug + "d",
		"CLIBinary":      p.Slug,
		"RelayBinary":    p.Slug + "-relay",
		"ControlBinary":  p.Slug + "-control",
		"ConfigDir":      p.Slug,
		"DataDir":        p.Slug,
		"URLScheme":      or(p.Identifiers.URLScheme, p.Slug),
		"EnvPrefix":      strings.ToUpper(strings.ReplaceAll(p.Slug, "-", "_")) + "_",
		"ProjectFile":    p.Slug + ".json",
		"BranchPrefix":   p.Slug + "/",
		"DatabaseFile":   p.Slug + ".db",
		"LogFile":        p.Slug + "d.log",
		"ProloguePrefix": p.Slug + "/1",
		"ApprovalStatus": "Waiting for approval in " + p.Name,

		// Names registered with the operating system, default endpoints, relay allowance (S03).
		"SystemdUnit":               p.Slug + ".service",
		"LaunchAgentLabel":          strings.Join(labels, ".") + "." + p.Slug + "d",
		"ScheduledTaskName":         p.Slug + "d",
		"WindowsServiceName":        p.Slug + "d",
		"CtlPipe":                   pipe + "-ctl",
		"HookPipe":                  pipe + "-hook",
		"KeychainLabel":             p.Slug + "-master-key",
		"DefaultRelayURL":           "wss://" + p.Hosts.Relay + "." + domain,
		"SecondRelayURL":            "wss://" + p.Hosts.Relay + "2." + domain,
		"PushGatewayURL":            "https://" + p.Hosts.Push + "." + domain,
		"ReleaseAPIURL":             "https://api.github.com/repos/" + org + "/" + p.Slug + "/releases/latest",
		"ReleaseDownloadURL":        "https://github.com/" + org + "/" + p.Slug + "/releases/download",
		"ReleasePublicKey":          or(p.ReleasePublicKey, ""),
		"SelfHostRelayFreeGBMonth":  strconv.Itoa(p.SelfHostRelay.FreeGBMonth),
		"SelfHostRelayThrottleKbps": strconv.Itoa(p.SelfHostRelay.ThrottleKbps),
	}
}

// parseBrand returns the package name and the string and integer constants of a Go file,
// the integers as their decimal text.
func parseBrand(t *testing.T, dir string) (string, map[string]string) {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, "internal", "brand", "brand_gen.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	consts := map[string]string{}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, s := range gd.Specs {
			vs := s.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				switch {
				case ok && lit.Kind == token.STRING:
					v, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					consts[n.Name] = v
				case ok && lit.Kind == token.INT:
					consts[n.Name] = lit.Value
				}
			}
		}
	}
	return f.Name.Name, consts
}

// nullPaths lists the dotted paths of every null in a product.json document, in
// the form `identifiers.go_module` and `plans[1].price_yearly`.
func nullPaths(v any, path string) []string {
	switch x := v.(type) {
	case map[string]any:
		var out []string
		for k, c := range x {
			p := k
			if path != "" {
				p = path + "." + k
			}
			out = append(out, nullPaths(c, p)...)
		}
		return out
	case []any:
		var out []string
		for i, c := range x {
			out = append(out, nullPaths(c, fmt.Sprintf("%s[%d]", path, i))...)
		}
		return out
	case nil:
		return []string{path}
	}
	return nil
}
