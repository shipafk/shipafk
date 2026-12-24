package env

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/vault"
	"github.com/shipafk/shipafk/internal/worktree"
)

// No failure message here prints a value, a masked value or a list of values.

const (
	readProject = "project-1"
	readValue   = "fixture-value-0123456789-abcdefgh"
)

type readNotifier struct{}

func (readNotifier) Notify(context.Context, string, any, rpc.Audience) {}

type readFailingAudit struct{}

func (readFailingAudit) Record(context.Context, audit.Entry) error {
	return errors.New("the log is full")
}

type readRig struct {
	svc   *Service
	db    *sql.DB
	clk   *clock.Fake
	outer string // the folder above the main checkout
	dir   string // the main checkout
}

func newReadRig(t *testing.T) readRig {
	t.Helper()
	outer := t.TempDir()
	dir := filepath.Join(outer, "main")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	db, err := store.Open(filepath.Join(data, brand.DatabaseFile))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at)
		VALUES (?, 'one', 'one', ?, 'main', 1)`, readProject, dir); err != nil {
		t.Fatal(err)
	}

	clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	ids := id.NewGenerator(clk.Now)
	secrets, err := secret.New(secret.NewFileProvider(filepath.Join(data, "master.key")))
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}
	sealer, err := vault.New(db, secrets, clk, ids)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: readNotifier{}, IDs: ids})
	t.Cleanup(func() { stop(); jobs.Wait() })
	lookup := func(ctx context.Context, projectID string) (string, error) {
		var path string
		err := db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&path)
		return path, err
	}
	repos, err := gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: readNotifier{}, Project: lookup,
		Env: func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("gitops.New: %v", err)
	}
	svc, err := New(Config{
		DB: db, Clock: clk, IDs: ids, Features: feature.New([]string{string(feature.Env)}, nil),
		Vault: sealer, Audit: audit.New(db, clk), Git: repos, Project: lookup,
		Worktrees: func() *worktree.Service { return nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return readRig{svc: svc, db: db, clk: clk, outer: outer, dir: dir}
}

// write puts a file below the main checkout.
func (r readRig) write(t *testing.T, name, content string) {
	t.Helper()
	path := filepath.Join(r.dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// git runs git in the main checkout.
func (r readRig) git(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func (r readRig) files(t *testing.T) map[string]File {
	t.Helper()
	files, err := r.svc.Mapping(context.Background(), readProject)
	if err != nil {
		t.Fatalf("Mapping: %v", err)
	}
	out := map[string]File{}
	for _, f := range files {
		out[f.Path] = f
	}
	return out
}

func (r readRig) auditRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := r.db.QueryRow(`SELECT count(*) FROM audit_log`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// protect makes .env.production a protected environment.
func (r readRig) protect(t *testing.T) {
	t.Helper()
	r.write(t, brand.ProjectFile, `{"environments":{"production":{"env_file":".env.production","protected":true}}}`)
	r.write(t, ".env.production", "# the payment key\nPAYMENT_KEY="+readValue+"\nMODE=live\n")
}

func readCaller(role rpc.Role) Caller {
	return Caller{MemberID: "member-1", DeviceID: "device-1", Role: role}
}

func readRefusal(t *testing.T, name string, err error, code, required string) {
	t.Helper()
	var refused *rpc.Error
	if !errors.As(err, &refused) {
		t.Errorf("%s: got %v, want an rpc error", name, err)
		return
	}
	if refused.DataCode != code || refused.RequiredRole != required {
		t.Errorf("%s: got %q needing %q, want %q needing %q", name, refused.DataCode, refused.RequiredRole, code, required)
	}
}

func TestF22_2_revealLeavesOneEntryWithoutTheValue(t *testing.T) {
	r := newReadRig(t)
	r.write(t, "api/.env", "API_KEY="+readValue+"\n")

	got, err := r.svc.Reveal(context.Background(), readCaller(rpc.RoleMember), readProject, "api/.env", "API_KEY")
	if err != nil {
		t.Fatalf("Reveal: %v", err)
	}
	if got != readValue {
		t.Error("Reveal did not return the value of the file")
	}
	if n := r.auditRows(t); n != 1 {
		t.Fatalf("audit entries = %d, want 1", n)
	}
	var member, device, action, target, detail string
	if err := r.db.QueryRow(`SELECT member_id, device_id, action, target, detail FROM audit_log`).
		Scan(&member, &device, &action, &target, &detail); err != nil {
		t.Fatal(err)
	}
	if member != "member-1" || device != "device-1" || action != "env.reveal" || target != "api/.env#API_KEY" {
		t.Errorf("entry: member %q, device %q, action %q, target %q", member, device, action, target)
	}
	if !strings.Contains(detail, `"file":"api/.env"`) || !strings.Contains(detail, `"key":"API_KEY"`) {
		t.Error("the detail does not name the file and the key")
	}
	for _, column := range []string{member, device, action, target, detail} {
		if strings.Contains(column, readValue) {
			t.Error("the audit entry holds the value")
		}
	}
}

func TestF22_2_revealIsRefusedWhenTheEntryCannotBeWritten(t *testing.T) {
	r := newReadRig(t)
	r.write(t, ".env", "API_KEY="+readValue+"\n")
	r.svc.cfg.Audit = readFailingAudit{}

	got, err := r.svc.Reveal(context.Background(), readCaller(rpc.RoleOwner), readProject, ".env", "API_KEY")
	if err == nil || got != "" {
		t.Fatal("Reveal answered without an audit entry")
	}
	if strings.Contains(err.Error(), readValue) {
		t.Error("the error holds the value")
	}
}

func TestF22_2_revealOfAnUnknownKeyRecordsNothing(t *testing.T) {
	r := newReadRig(t)
	r.write(t, ".env", "API_KEY="+readValue+"\n")
	for _, key := range []string{"", "OTHER"} {
		_, err := r.svc.Reveal(context.Background(), readCaller(rpc.RoleOwner), readProject, ".env", key)
		readRefusal(t, "key "+key, err, "not_found", "")
	}
	if n := r.auditRows(t); n != 0 {
		t.Errorf("audit entries = %d, want 0", n)
	}
}

func TestF22_4_aMemberSeesKeysButCannotReveal(t *testing.T) {
	r := newReadRig(t)
	r.protect(t)

	file := r.files(t)[".env.production"]
	if !file.Protected || file.Environment != "production" || file.MinRole != rpc.RoleAdmin || file.Keys != 2 {
		t.Errorf("file: %+v", file)
	}
	entries, err := r.svc.Get(context.Background(), readProject, ".env.production")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(entries) != 2 || entries[0].Key != "PAYMENT_KEY" || entries[1].Key != "MODE" {
		t.Fatalf("Get returned %d entries or other keys", len(entries))
	}
	if !strings.Contains(entries[0].Comment, "the payment key") || entries[0].Flagged {
		t.Error("the comment or the flag of the first entry is wrong")
	}
	if strings.Contains(entries[0].Masked, readValue) || entries[1].Masked != maskDots {
		t.Error("a value is not masked")
	}

	for _, c := range []struct {
		name string
		role rpc.Role
	}{{"member", rpc.RoleMember}, {"viewer", rpc.RoleViewer}} {
		got, err := r.svc.Reveal(context.Background(), readCaller(c.role), readProject, ".env.production", "PAYMENT_KEY")
		if got != "" {
			t.Errorf("%s got a value", c.name)
		}
		readRefusal(t, c.name, err, "permission_denied", "admin")
	}
	if n := r.auditRows(t); n != 0 {
		t.Errorf("audit entries after refusals = %d, want 0", n)
	}
	if _, err := r.svc.Reveal(context.Background(), readCaller(rpc.RoleAdmin), readProject, ".env.production", "PAYMENT_KEY"); err != nil {
		t.Errorf("admin: %v", err)
	}
}

func TestF22_4_checkValueRole(t *testing.T) {
	const none = rpc.Role(0)
	roles := []rpc.Role{none, rpc.RoleViewer, rpc.RoleMember, rpc.RoleAdmin, rpc.RoleOwner}
	for _, c := range []struct {
		protected     bool
		minRole, need rpc.Role
	}{
		{false, none, rpc.RoleMember},
		{false, rpc.RoleViewer, rpc.RoleMember},
		{false, rpc.RoleMember, rpc.RoleMember},
		{false, rpc.RoleAdmin, rpc.RoleAdmin},
		{false, rpc.RoleOwner, rpc.RoleOwner},
		{true, none, rpc.RoleAdmin},
		{true, rpc.RoleViewer, rpc.RoleAdmin},
		{true, rpc.RoleMember, rpc.RoleAdmin},
		{true, rpc.RoleAdmin, rpc.RoleAdmin},
		{true, rpc.RoleOwner, rpc.RoleOwner},
	} {
		for _, role := range roles {
			err := checkValueRole(File{Protected: c.protected, MinRole: c.minRole}, role)
			name := "protected=" + map[bool]string{true: "yes", false: "no"}[c.protected] +
				" min_role=" + c.minRole.String() + " role=" + role.String()
			if role >= c.need {
				if err != nil {
					t.Errorf("%s: refused: %v", name, err)
				}
				continue
			}
			readRefusal(t, name, err, "permission_denied", c.need.String())
		}
	}
}

func TestF22_4_theStrictestEnvironmentOfASharedFileCounts(t *testing.T) {
	r := newReadRig(t)
	r.write(t, brand.ProjectFile, `{"environments":{
		"a-open":{"env_file":".env.shared"},
		"b-guarded":{"env_file":"./.env.shared","protected":true,"min_role":"member"},
		"c-guarded":{"env_file":".env.both","protected":true},
		"d-raised":{"env_file":".env.both","min_role":"owner"}}}`)
	r.write(t, ".env.shared", "KEY="+readValue+"\n")
	r.write(t, ".env.both", "KEY="+readValue+"\n")

	files := r.files(t)
	if f := files[".env.shared"]; !f.Protected || f.MinRole != rpc.RoleMember || f.Environment != "b-guarded" {
		t.Errorf(".env.shared: %+v", f)
	}
	if f := files[".env.both"]; !f.Protected || f.MinRole != rpc.RoleOwner || f.Environment != "d-raised" {
		t.Errorf(".env.both: %+v", f)
	}
	_, err := r.svc.Reveal(context.Background(), readCaller(rpc.RoleMember), readProject, ".env.shared", "KEY")
	readRefusal(t, "member", err, "permission_denied", "admin")
	_, err = r.svc.Reveal(context.Background(), readCaller(rpc.RoleAdmin), readProject, ".env.both", "KEY")
	readRefusal(t, "admin", err, "permission_denied", "owner")
}

func TestF22_5_aTrackedFileIsMarked(t *testing.T) {
	r := newReadRig(t)
	r.write(t, ".env", "A=1\n")
	r.write(t, ".env.production", "A=1\n")
	r.write(t, "api/.env", "A=1\n")
	r.git(t, "init", "-q")
	r.git(t, "add", "-f", ".env.production", "api/.env")

	files := r.files(t)
	for name, want := range map[string]bool{".env": false, ".env.production": true, "api/.env": true} {
		if f, ok := files[name]; !ok || f.Tracked != want {
			t.Errorf("%s: listed %v, tracked %v, want %v", name, ok, f.Tracked, want)
		}
	}
}

func TestF22_mappingLeavesOutDependenciesAndWorktrees(t *testing.T) {
	r := newReadRig(t)
	r.git(t, "init", "-q")
	r.write(t, ".env", "A=1\nB=2\nA=3\n")
	r.write(t, "web/.env.local", "A=1\n")
	r.write(t, "notes.txt", "A=1\n")
	r.write(t, "node_modules/pkg/.env", "A=1\n")
	r.write(t, ".git/.env", "A=1\n")
	r.write(t, "trees/one/.git", "gitdir: /somewhere/.git/worktrees/one\n")
	r.write(t, "trees/one/.env", "A=1\n")
	r.write(t, "vendor/lib/.git", "gitdir: ../../.git/modules/lib\n")

	files := r.files(t)
	var names []string
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	if want := []string{".env", "web/.env.local"}; !slices.Equal(names, want) {
		t.Errorf("files = %v, want %v", names, want)
	}
	if files[".env"].Keys != 2 {
		t.Errorf("keys = %d, want 2", files[".env"].Keys)
	}
}

func TestF22_mappingStopsAtOneHundredFiles(t *testing.T) {
	r := newReadRig(t)
	for i := range maxFiles + 5 {
		r.write(t, ".env.n"+strings.Repeat("x", i), "A=1\n")
	}
	if n := len(r.files(t)); n != maxFiles {
		t.Errorf("files = %d, want %d", n, maxFiles)
	}
}

func TestF22_pathsOutsideTheMappingAreRefused(t *testing.T) {
	r := newReadRig(t)
	line := "KEY=" + readValue + "\n"
	r.write(t, ".env", line)
	r.write(t, "settings.txt", line)
	r.write(t, "node_modules/.env", line)
	if err := os.WriteFile(filepath.Join(r.outer, ".env"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".env", filepath.Join(r.dir, ".env.link")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := os.Symlink(filepath.Join(r.outer, ".env"), filepath.Join(r.dir, ".env.out")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	for _, path := range []string{
		"settings.txt", "node_modules/.env", "../.env", "./.env", "web/../.env",
		filepath.Join(r.dir, ".env"), ".env.link", ".env.out", "",
	} {
		_, err := r.svc.Get(context.Background(), readProject, path)
		readRefusal(t, "get "+path, err, "not_found", "")
		got, err := r.svc.Reveal(context.Background(), readCaller(rpc.RoleOwner), readProject, path, "KEY")
		if got != "" {
			t.Errorf("reveal %q returned a value", path)
		}
		readRefusal(t, "reveal "+path, err, "not_found", "")
	}
	if n := r.auditRows(t); n != 0 {
		t.Errorf("audit entries = %d, want 0", n)
	}
}

func TestF22_aProtectedLinkProtectsItsTarget(t *testing.T) {
	r := newReadRig(t)
	r.write(t, brand.ProjectFile, `{"environments":{"production":{"env_file":".env.production","protected":true}}}`)
	r.write(t, ".env.real", "KEY="+readValue+"\n")
	if err := os.Symlink(".env.real", filepath.Join(r.dir, ".env.production")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	_, err := r.svc.Reveal(context.Background(), readCaller(rpc.RoleMember), readProject, ".env.real", "KEY")
	readRefusal(t, "member", err, "permission_denied", "admin")
}

func TestF22_masksNeverShowMoreThanAThird(t *testing.T) {
	for _, c := range []struct{ name, value, want string }{
		{"empty", "", maskDots},
		{"short", "abc", maskDots},
		{"eleven", "abcdefghijk", maskDots},
		{"twelve", "abcdefghijkl", "ab" + maskDots + "kl"},
		{"fifteen", "abcdefghijklmno", "abc" + maskDots + "no"},
		{"long", "abcdefghijklmnopqrstuvwxyz", "abcd" + maskDots + "wxyz"},
		{"runes", "äbcdefghijkö", "äb" + maskDots + "kö"},
		{"url with a path", "postgres://user:pw@db.example:5432/app", "postgres://" + maskDots + "app"},
		{"url with a host", "redis://default:pw123456@cache", "redis://" + maskDots + "cache"},
		{"url with a query", "postgres://u:pw@host.example/app?password=zzzz", "postgres://" + maskDots + "app"},
		{"url of one part", "https://opaquetokenvalue123", "https://" + maskDots},
		{"url with a long end", "https://h.example/abcdefghijklmnopqrstuvwxyz0123456789", "https://" + maskDots},
	} {
		got := maskValue(c.value)
		if got != c.want {
			t.Errorf("%s: the mask is not the expected one", c.name)
		}
		// The scheme of a URL is not part of the secret.
		shown := strings.Replace(strings.TrimPrefix(got, urlScheme.FindString(c.value)), maskDots, "", 1)
		if 3*utf8.RuneCountInString(shown) > utf8.RuneCountInString(c.value) {
			t.Errorf("%s: the mask shows more than a third", c.name)
		}
	}
	for n := range 100 {
		value := strings.Repeat("v", n)
		shown := strings.Replace(maskValue(value), maskDots, "", 1)
		if 3*len(shown) > n || len(shown) > 8 {
			t.Errorf("length %d: the mask shows %d characters", n, len(shown))
		}
	}
}

func TestF22_secretsHoldTheLongValuesOfMappedFiles(t *testing.T) {
	r := newReadRig(t)
	r.write(t, ".env", "LONG="+readValue+"\nEIGHT=12345678\nSEVEN=1234567\n")
	r.write(t, "api/.env", "COPY="+readValue+"\n")
	r.write(t, "settings.txt", "OTHER=not-an-env-file-value\n")

	got := r.svc.Secrets(context.Background(), readProject)
	want := []string{"12345678", readValue}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("Secrets returned %d values, want the %d long ones", len(got), len(want))
	}
}

func TestF22_secretsAreKeptUntilAFileChanges(t *testing.T) {
	r := newReadRig(t)
	ctx := context.Background()
	path := filepath.Join(r.dir, ".env")
	stamp := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	put := func(value string, at time.Time) {
		t.Helper()
		r.write(t, ".env", "KEY="+value+"\n")
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	has := func(step, value string) {
		t.Helper()
		if !slices.Equal(r.svc.Secrets(ctx, readProject), []string{value}) {
			t.Errorf("%s: not the expected value", step)
		}
	}

	put("first-value", stamp)
	has("first read", "first-value")
	put("other-value", stamp)
	has("same time within 10 seconds", "first-value")
	r.clk.Advance(10 * time.Second)
	has("after 10 seconds", "other-value")
	put("third-value", stamp.Add(time.Hour))
	has("changed time", "third-value")
}

func TestF22_secretsTellNoneFromUnknown(t *testing.T) {
	r := newReadRig(t)
	if got := r.svc.Secrets(context.Background(), readProject); got == nil || len(got) != 0 {
		t.Error("a project without env files: want an empty slice")
	}
	if got := r.svc.Secrets(context.Background(), "project-none"); got != nil {
		t.Error("an unknown project: want nil")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	r.clk.Advance(time.Minute)
	if got := r.svc.Secrets(cancelled, readProject); got != nil {
		t.Error("a cancelled call: want nil")
	}
}
