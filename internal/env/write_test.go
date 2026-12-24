package env

// The tests never print the content of a file or a value: a failure says only what differs.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs/confine"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/vault"
	"github.com/shipafk/shipafk/internal/worktree"
)

const (
	wrProject = "01J00000000000000000000001"
	wrMember  = "01J00000000000000000000002"
	wrDevice  = "01J00000000000000000000003"

	wrOld  = "wrvalueold0001"
	wrNew  = "wrvaluenew0002"
	wrNext = "wrvaluenext0003"
)

var (
	wrAdmin = Caller{MemberID: wrMember, DeviceID: wrDevice, Role: rpc.RoleAdmin}
	wrPlain = Caller{MemberID: wrMember, DeviceID: wrDevice, Role: rpc.RoleMember}
)

type wrKey []byte

func (k wrKey) MasterKey() ([]byte, error) { return bytes.Clone(k), nil }

type wrNotifier struct{}

func (wrNotifier) Notify(context.Context, string, any, rpc.Audience) {}

// wrAudit writes to the real log. before runs first: it is the step between keeping the old
// version and replacing the file.
type wrAudit struct {
	log    *audit.Log
	before func() error
}

func (a *wrAudit) Record(ctx context.Context, e audit.Entry) error {
	if a.before != nil {
		if err := a.before(); err != nil {
			return err
		}
	}
	return a.log.Record(ctx, e)
}

type wrLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *wrLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *wrLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type wrRig struct {
	svc   *Service
	db    *sql.DB
	dbDir string
	main  string
	audit *wrAudit
	log   *wrLog
}

func wrGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v", args[0], err)
	}
}

func wrWrite(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func wrRead(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newWrRig(t *testing.T) *wrRig {
	t.Helper()
	r := &wrRig{dbDir: t.TempDir(), main: t.TempDir(), log: &wrLog{}}
	db, err := store.Open(filepath.Join(r.dbDir, brand.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r.db = db
	r.exec(t, `INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'Ravi', 'owner', 1)`, wrMember)
	r.exec(t, `INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'p', ?, 'main', 1)`,
		wrProject, r.main)
	wrGit(t, r.main, "init", "-q")

	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	ids := id.NewGenerator(clk.Now)
	st, err := secret.New(wrKey(bytes.Repeat([]byte{7}, secret.MasterKeySize)))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := vault.New(db, st, clk, ids)
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(ctx context.Context, projectID string) (string, error) {
		var dir string
		err := db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir)
		return dir, err
	}
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: wrNotifier{}, IDs: ids})
	t.Cleanup(func() { stop(); jobs.Wait() })
	repos, err := gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: wrNotifier{}, Project: lookup,
		Env: func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.audit = &wrAudit{log: audit.New(db, clk)}
	r.svc, err = New(Config{
		DB: db, Clock: clk, IDs: ids, Features: feature.New([]string{string(feature.Env)}, nil),
		Logger: slog.New(slog.NewTextHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Vault:  keys, Audit: r.audit, Git: repos, Project: lookup,
		Worktrees: func() *worktree.Service { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *wrRig) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (r *wrRig) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (r *wrRig) history(t *testing.T, name string) []Version {
	t.Helper()
	list, err := r.svc.History(context.Background(), wrProject, name)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	return list
}

// noTemp fails when a temporary file is left in the main checkout.
func (r *wrRig) noTemp(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(r.main, ".*.tmp"))
	if err != nil || len(left) != 0 {
		t.Errorf("%d temporary files left, err %v", len(left), err)
	}
}

func wrRefused(t *testing.T, err error, code, role string) {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) || e.DataCode != code || e.RequiredRole != role {
		t.Errorf("err = %v, want %s with role %q", err, code, role)
	}
}

func TestF22_3_RestoreGivesTheEarlierBytesExactly(t *testing.T) {
	r := newWrRig(t)
	ctx := context.Background()
	before := "\ufeff# database\r\nexport URL=\"" + wrOld + "\" # inline\r\n\r\nOTHER=1"
	wrWrite(t, r.main, ".env", before)

	version, err := r.svc.Set(ctx, wrAdmin, wrProject, ".env", "URL", wrNew, false)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	after := wrRead(t, r.main, ".env")
	if after == before {
		t.Fatal("Set changed nothing")
	}
	restored, err := r.svc.Restore(ctx, wrAdmin, wrProject, ".env", version)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if wrRead(t, r.main, ".env") != before {
		t.Error("the restored file differs from the earlier one")
	}

	list := r.history(t, ".env")
	if len(list) != 2 || list[0].ID != restored || list[1].ID != version {
		t.Fatalf("history has %d entries or the wrong order", len(list))
	}
	for _, v := range list {
		if v.Member != "Ravi" || v.Time.IsZero() || !slices.Equal(v.ChangedKeys, []string{"URL"}) {
			t.Errorf("version = %+v", v)
		}
	}
	// A restore is itself a version, so it can be undone.
	if _, err := r.svc.Restore(ctx, wrAdmin, wrProject, ".env", restored); err != nil {
		t.Fatalf("Restore of the restore: %v", err)
	}
	if wrRead(t, r.main, ".env") != after {
		t.Error("undoing the restore did not give the changed file")
	}

	rows, err := r.db.Query(`SELECT action, target FROM audit_log ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var action, target string
		if err := rows.Scan(&action, &target); err != nil {
			t.Fatal(err)
		}
		if target != ".env" {
			t.Errorf("audit target of %s is not the file", action)
		}
		actions = append(actions, action)
	}
	if !slices.Equal(actions, []string{"env.set", "env.restore", "env.restore"}) {
		t.Errorf("audit actions = %v", actions)
	}
}

func TestF22_UnsetRemovesTheKeyAndRestoreBringsItBack(t *testing.T) {
	r := newWrRig(t)
	ctx := context.Background()
	before := "A=" + wrOld + "\nB=2\n"
	wrWrite(t, r.main, ".env", before)

	version, err := r.svc.Unset(ctx, wrPlain, wrProject, ".env", "A", false)
	if err != nil {
		t.Fatalf("Unset: %v", err)
	}
	if wrRead(t, r.main, ".env") != "B=2\n" {
		t.Error("Unset left the wrong content")
	}
	_, err = r.svc.Unset(ctx, wrPlain, wrProject, ".env", "A", false)
	wrRefused(t, err, "not_found", "")
	if n := r.count(t, "env_history"); n != 1 {
		t.Errorf("%d versions, want 1", n)
	}
	if _, err := r.svc.Restore(ctx, wrPlain, wrProject, ".env", version); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if wrRead(t, r.main, ".env") != before {
		t.Error("the restored file differs from the earlier one")
	}
}

func TestF22_4_ProtectedFilesNeedTheRole(t *testing.T) {
	for _, c := range []struct {
		name, environment, role string
		allowed                 Caller
	}{
		{"protected", `{"env_file":".env.production","protected":true}`, "admin", wrAdmin},
		{"protected, min_role member", `{"env_file":".env.production","protected":true,"min_role":"member"}`, "admin", wrAdmin},
		{"min_role owner", `{"env_file":".env.production","min_role":"owner"}`, "owner",
			Caller{MemberID: wrMember, DeviceID: wrDevice, Role: rpc.RoleOwner}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newWrRig(t)
			ctx := context.Background()
			before := "A=" + wrOld + "\n"
			wrWrite(t, r.main, ".env.production", before)
			wrWrite(t, r.main, brand.ProjectFile, `{"environments":{"production":`+c.environment+`}}`)

			version, err := r.svc.Set(ctx, c.allowed, wrProject, ".env.production", "A", wrNew, false)
			if err != nil {
				t.Fatalf("Set with the role: %v", err)
			}
			changed := wrRead(t, r.main, ".env.production")

			_, err = r.svc.Set(ctx, wrPlain, wrProject, ".env.production", "A", wrNext, false)
			wrRefused(t, err, "permission_denied", c.role)
			_, err = r.svc.Unset(ctx, wrPlain, wrProject, ".env.production", "A", false)
			wrRefused(t, err, "permission_denied", c.role)
			_, err = r.svc.Restore(ctx, wrPlain, wrProject, ".env.production", version)
			wrRefused(t, err, "permission_denied", c.role)

			if wrRead(t, r.main, ".env.production") != changed {
				t.Error("a refused change changed the file")
			}
			if h, a := r.count(t, "env_history"), r.count(t, "audit_log"); h != 1 || a != 1 {
				t.Errorf("%d versions and %d audit entries, want 1 and 1", h, a)
			}
			if _, err := r.svc.Unset(ctx, c.allowed, wrProject, ".env.production", "A", false); err != nil {
				t.Errorf("Unset with the role: %v", err)
			}
			if _, err := r.svc.Restore(ctx, c.allowed, wrProject, ".env.production", version); err != nil {
				t.Errorf("Restore with the role: %v", err)
			}
		})
	}
}

func TestF22_5_ATrackedFileCanStillBeEdited(t *testing.T) {
	r := newWrRig(t)
	wrWrite(t, r.main, ".env", "A="+wrOld+"\n")
	wrGit(t, r.main, "add", "-f", ".env")
	wrGit(t, r.main, "commit", "-q", "-m", "env")

	if _, err := r.svc.Set(context.Background(), wrPlain, wrProject, ".env", "A", wrNew, false); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if wrRead(t, r.main, ".env") != "A="+wrNew+"\n" {
		t.Error("the tracked file was not changed as asked")
	}
}

func TestF22_Version21RemovesVersion1AndNothingIsInClearText(t *testing.T) {
	r := newWrRig(t)
	ctx := context.Background()
	wrWrite(t, r.main, ".env", "A="+wrOld+"\n")

	var versions []string
	for i := range 21 {
		v, err := r.svc.Set(ctx, wrPlain, wrProject, ".env", "A", wrNew+strconv.Itoa(i), false)
		if err != nil {
			t.Fatalf("Set %d: %v", i, err)
		}
		versions = append(versions, v)
	}
	list := r.history(t, ".env")
	if len(list) != 20 || r.count(t, "env_history") != 20 {
		t.Fatalf("%d versions listed, want 20 listed and stored", len(list))
	}
	if list[0].ID != versions[20] || list[19].ID != versions[1] {
		t.Error("the kept versions are not the newest 20")
	}
	_, err := r.svc.Restore(ctx, wrPlain, wrProject, ".env", versions[0])
	wrRefused(t, err, "not_found", "")

	files, err := os.ReadDir(r.dbDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range files {
		if e.IsDir() {
			continue
		}
		data := []byte(wrRead(t, r.dbDir, e.Name()))
		for _, v := range []string{wrOld, wrNew} {
			if bytes.Contains(data, []byte(v)) {
				t.Errorf("%s holds a value in clear text", e.Name())
			}
		}
	}
	for _, v := range []string{wrOld, wrNew} {
		if strings.Contains(r.log.String(), v) {
			t.Error("the log holds a value")
		}
	}
}

func TestF22_AFailedStepLeavesTheOldFile(t *testing.T) {
	errStep := errors.New("step failed")
	for name, arrange := range map[string]func(t *testing.T, r *wrRig){
		"audit": func(_ *testing.T, r *wrRig) { r.audit.before = func() error { return errStep } },
		"rename": func(t *testing.T, _ *wrRig) {
			was := renameEnv
			t.Cleanup(func() { renameEnv = was })
			renameEnv = func(*confine.Root, string, string) error { return errStep }
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWrRig(t)
			before := "A=" + wrOld + "\n"
			wrWrite(t, r.main, ".env", before)
			arrange(t, r)

			_, err := r.svc.Set(context.Background(), wrPlain, wrProject, ".env", "A", wrNew, false)
			if !errors.Is(err, errStep) {
				t.Errorf("err = %v, want the failed step", err)
			}
			if wrRead(t, r.main, ".env") != before {
				t.Error("the file changed")
			}
			if n := r.count(t, "env_history"); n != 0 {
				t.Errorf("%d versions of a change that did not happen", n)
			}
			r.noTemp(t)
		})
	}
}

func TestF22_AChangeByAnotherProgramIsKept(t *testing.T) {
	r := newWrRig(t)
	wrWrite(t, r.main, ".env", "A="+wrOld+"\n")
	theirs := "A=" + wrNext + "\n"
	r.audit.before = func() error {
		return os.WriteFile(filepath.Join(r.main, ".env"), []byte(theirs), 0o644)
	}

	_, err := r.svc.Set(context.Background(), wrPlain, wrProject, ".env", "A", wrNew, false)
	wrRefused(t, err, "conflict", "")
	if wrRead(t, r.main, ".env") != theirs {
		t.Error("the other program's change is gone")
	}
	r.noTemp(t)
}

func TestF22_TwoChangesAtOnceBothArrive(t *testing.T) {
	r := newWrRig(t)
	wrWrite(t, r.main, ".env", "A=1\nB=2\n")

	var wg sync.WaitGroup
	for _, c := range [][2]string{{"A", wrOld}, {"B", wrNew}} {
		wg.Go(func() {
			if _, err := r.svc.Set(context.Background(), wrPlain, wrProject, ".env", c[0], c[1], false); err != nil {
				t.Errorf("Set %s: %v", c[0], err)
			}
		})
	}
	wg.Wait()
	if wrRead(t, r.main, ".env") != "A="+wrOld+"\nB="+wrNew+"\n" {
		t.Error("one of the two changes is missing")
	}
	if n := r.count(t, "env_history"); n != 2 {
		t.Errorf("%d versions, want 2", n)
	}
}

func TestF22_ApplyToWorktreesChangesOnlyTheKey(t *testing.T) {
	r := newWrRig(t)
	ctx := context.Background()
	wrWrite(t, r.main, ".env", "A="+wrOld+"\nMAIN=1\n")
	has, ended, lacks := t.TempDir(), t.TempDir(), t.TempDir()
	own := "# own\nLOCAL=2\nA=" + wrOld + "\n"
	wrWrite(t, has, ".env", own)
	wrWrite(t, ended, ".env", own)
	for i, s := range []struct{ state, dir string }{{"working", has}, {"ended", ended}, {"parked", lacks}} {
		r.exec(t, `INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
			VALUES (?, ?, ?, 'agent', 'session', ?, ?, 1, 1, 1)`, "s"+strconv.Itoa(i), wrProject, wrMember, s.state, s.dir)
	}

	if _, err := r.svc.Set(ctx, wrPlain, wrProject, ".env", "A", wrNew, true); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if wrRead(t, has, ".env") != "# own\nLOCAL=2\nA="+wrNew+"\n" {
		t.Error("the copy of the active session is wrong")
	}
	if wrRead(t, ended, ".env") != own {
		t.Error("the copy of an ended session changed")
	}
	if _, err := os.Stat(filepath.Join(lacks, ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file was made in a worktree without one: %v", err)
	}
	if !strings.Contains(r.log.String(), "changed=1 failed=0") {
		t.Error("the log does not report one changed worktree")
	}

	if _, err := r.svc.Unset(ctx, wrPlain, wrProject, ".env", "A", true); err != nil {
		t.Fatalf("Unset: %v", err)
	}
	if wrRead(t, has, ".env") != "# own\nLOCAL=2\n" {
		t.Error("the key was not removed from the copy alone")
	}
	for _, v := range []string{wrOld, wrNew} {
		if strings.Contains(r.log.String(), v) {
			t.Error("the log holds a value")
		}
	}
}

func TestF22_ALinkInPlaceOfAWorktreeIsNotFollowed(t *testing.T) {
	r := newWrRig(t)
	wrWrite(t, r.main, ".env", "A="+wrOld+"\n")
	outside, tree := t.TempDir(), filepath.Join(t.TempDir(), "tree")
	wrWrite(t, outside, ".env", "A="+wrOld+"\n")
	if err := os.Symlink(outside, tree); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES ('s0', ?, ?, 'agent', 'session', 'working', ?, 1, 1, 1)`, wrProject, wrMember, tree)

	if _, err := r.svc.Set(context.Background(), wrPlain, wrProject, ".env", "A", wrNew, true); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if wrRead(t, outside, ".env") != "A="+wrOld+"\n" {
		t.Error("the change went through the link")
	}
	if !strings.Contains(r.log.String(), "changed=0 failed=1") {
		t.Error("the log does not report the worktree that was left out")
	}
}

func TestF22_TheReplacedFileIsForTheOwnerOnly(t *testing.T) {
	for _, c := range []struct {
		name       string
		from, want os.FileMode
	}{
		{"open to all", 0o644, 0o600},
		{"read only stays read only", 0o400, 0o400},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newWrRig(t)
			wrWrite(t, r.main, ".env", "A="+wrOld+"\n")
			p := filepath.Join(r.main, ".env")
			if err := os.Chmod(p, c.from); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(p, 0o600) })

			if _, err := r.svc.Set(context.Background(), wrPlain, wrProject, ".env", "A", wrNew, false); err != nil {
				t.Fatalf("Set: %v", err)
			}
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			// Windows shows no more of a mode than the read-only attribute.
			if runtime.GOOS != "windows" && info.Mode().Perm() != c.want {
				t.Errorf("mode = %o, want %o", info.Mode().Perm(), c.want)
			}
			if (info.Mode().Perm()&0o200 == 0) != (c.want&0o200 == 0) {
				t.Errorf("read-only = %v after mode %o", info.Mode().Perm()&0o200 == 0, c.from)
			}
			if wrRead(t, r.main, ".env") != "A="+wrNew+"\n" {
				t.Error("the file was not changed")
			}
		})
	}
}

func TestF22_KeysValuesAndPathsAreChecked(t *testing.T) {
	r := newWrRig(t)
	ctx := context.Background()
	before := "A=1\n"
	wrWrite(t, r.main, ".env", before)
	wrWrite(t, r.main, "notes.txt", before)

	for _, key := range []string{"", "1A", "A-B", "A B", "A=B", "A\nB", strings.Repeat("A", 129)} {
		_, err := r.svc.Set(ctx, wrPlain, wrProject, ".env", key, "v", false)
		wrRefused(t, err, "invalid_argument", "")
		_, err = r.svc.Unset(ctx, wrPlain, wrProject, ".env", key, false)
		wrRefused(t, err, "invalid_argument", "")
	}
	for _, value := range []string{strings.Repeat("v", 64*1024+1), "a\x00b", "a\xffb"} {
		_, err := r.svc.Set(ctx, wrPlain, wrProject, ".env", "A", value, false)
		wrRefused(t, err, "invalid_argument", "")
	}
	for _, name := range []string{"notes.txt", "../.env", ".env.missing"} {
		_, err := r.svc.Set(ctx, wrPlain, wrProject, name, "A", "v", false)
		wrRefused(t, err, "not_found", "")
		_, err = r.svc.History(ctx, wrProject, name)
		wrRefused(t, err, "not_found", "")
	}
	if wrRead(t, r.main, ".env") != before || r.count(t, "env_history") != 0 {
		t.Error("a refused change left a trace")
	}
	if _, err := r.svc.Set(ctx, wrPlain, wrProject, ".env", strings.Repeat("A", 128), strings.Repeat("v", 64*1024), false); err != nil {
		t.Errorf("Set at both limits: %v", err)
	}
}
