package vault_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/vault"
)

type masterKey []byte

func (k masterKey) MasterKey() ([]byte, error) { return bytes.Clone(k), nil }

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func newStore(t *testing.T, k masterKey) *secret.Store {
	t.Helper()
	st, err := secret.New(k)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func openDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(dir, brand.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newVault(db *sql.DB, st *secret.Store) (*vault.Vault, error) {
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	return vault.New(db, st, clk, id.NewGenerator(clk.Now))
}

type rig struct {
	dir string
	db  *sql.DB
	st  *secret.Store
	v   *vault.Vault
	sec *testkit.Secrets
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{dir: t.TempDir(), st: newStore(t, randomBytes(t, 32)), sec: testkit.NewSecrets()}
	r.db = openDB(t, r.dir)
	v, err := newVault(r.db, r.st)
	if err != nil {
		t.Fatal(err)
	}
	r.v = v
	return r
}

func (r *rig) keyFile() string { return filepath.Join(r.dir, "keys", "vault.key") }

func (r *rig) put(t *testing.T, scope vault.Scope, scopeID, key, value string) string {
	t.Helper()
	got, err := r.v.Put(context.Background(), scope, scopeID, key, value)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	return got
}

func (r *rig) row(t *testing.T, secretID string) (nonce, ciphertext []byte) {
	t.Helper()
	if err := r.db.QueryRow(`SELECT nonce, ciphertext FROM secrets WHERE id = ?`, secretID).Scan(&nonce, &ciphertext); err != nil {
		t.Fatal(err)
	}
	return nonce, ciphertext
}

func (r *rig) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// assertFilesClean fails when any file of the data directory holds a registered secret.
func (r *rig) assertFilesClean(t *testing.T) {
	t.Helper()
	err := filepath.WalkDir(r.dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		r.sec.AssertAbsent(t, filepath.Base(path), data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRoundTripKeepsPlaintextOffDisk(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	value := r.sec.New(t, "vault value")

	blob, err := os.ReadFile(r.keyFile())
	if err != nil {
		t.Fatalf("no data key file: %v", err)
	}
	dataKey, err := r.st.Unwrap("vault", blob)
	if err != nil || len(dataKey) != 32 {
		t.Fatalf("the data key file does not unwrap to 32 bytes: %v", err)
	}
	r.sec.Add(t, "data key", string(dataKey))
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(r.keyFile())
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("data key file is not mode 0600: %v", err)
		}
	}
	if entries, err := os.ReadDir(filepath.Dir(r.keyFile())); err != nil || len(entries) != 1 {
		t.Errorf("keys directory holds %d entries, want only the data key (%v)", len(entries), err)
	}

	secretID := r.put(t, "project", "p1", "API_KEY", value)
	if got, err := r.v.Get(ctx, secretID); err != nil || got != value {
		t.Fatalf("Get did not return the stored value: %v", err)
	}
	r.assertFilesClean(t) // with the write-ahead log still there
	if err := r.db.Close(); err != nil {
		t.Fatal(err)
	}
	r.assertFilesClean(t)

	// A second start reuses the key file and reads what the first one stored.
	v, err := newVault(openDB(t, r.dir), r.st)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v.Get(ctx, secretID); err != nil || got != value {
		t.Fatalf("Get after reopening did not return the stored value: %v", err)
	}
	if after, err := os.ReadFile(r.keyFile()); err != nil || !bytes.Equal(after, blob) {
		t.Errorf("the data key file changed on reopening: %v", err)
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if got := fmt.Sprintf(format, v); got != "vault.Vault{key hidden}" {
			t.Errorf("%s of the vault does not hide its state", format)
		}
	}
}

func TestPutGetValuesDelete(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)

	first := r.put(t, "project", "p1", "A", "one")
	if again := r.put(t, "project", "p1", "A", "two"); again != first {
		t.Errorf("replacing a value changed the id")
	}
	r.put(t, "project", "p1", "B", "")
	r.put(t, "project", "p2", "A", "other project")
	r.put(t, "member", "p1", "A", "other scope")

	got, err := r.v.Values(ctx, "project", "p1")
	if err != nil || !maps.Equal(got, map[string]string{"A": "two", "B": ""}) {
		t.Fatalf("Values returned %d entries or wrong ones: %v", len(got), err)
	}
	if got, err := r.v.Values(ctx, "server", "none"); err != nil || len(got) != 0 {
		t.Errorf("Values of an empty scope: %d entries, %v", len(got), err)
	}

	for range 2 { // the second time the secret is already gone
		if err := r.v.Delete(ctx, "project", "p1", "A"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	_, err = r.v.Get(ctx, first)
	var re *rpc.Error
	if !errors.As(err, &re) || re.DataCode != "not_found" {
		t.Errorf("Get of a missing id: %v, want not_found", err)
	}
	if got, err := r.v.Values(ctx, "project", "p1"); err != nil || !maps.Equal(got, map[string]string{"B": ""}) {
		t.Errorf("Delete removed more or less than one secret: %v", err)
	}
	if _, err := r.v.Put(ctx, "team", "t1", "A", "x"); err == nil {
		t.Error("Put accepted a scope that does not exist")
	}
}

func TestSealOpen(t *testing.T) {
	r := newRig(t)
	plain := []byte(r.sec.New(t, "sealed value"))
	nonce, ciphertext, err := r.v.Seal("purpose", plain)
	if err != nil || len(nonce) != 24 {
		t.Fatalf("Seal: nonce of %d bytes, %v", len(nonce), err)
	}
	r.sec.AssertAbsent(t, "ciphertext", ciphertext)
	if got, err := r.v.Open("purpose", nonce, ciphertext); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("Open did not return the sealed bytes: %v", err)
	}

	damaged := bytes.Clone(ciphertext)
	damaged[0] ^= 1
	_, want := r.v.Open("other purpose", nonce, ciphertext)
	if want == nil {
		t.Fatal("Open accepted another purpose")
	}
	for name, c := range map[string]struct{ nonce, ciphertext []byte }{
		"short nonce":        {nonce[:12], ciphertext},
		"no nonce":           {nil, ciphertext},
		"other nonce":        {make([]byte, 24), ciphertext},
		"damaged ciphertext": {nonce, damaged},
		"short ciphertext":   {nonce, ciphertext[:8]},
	} {
		got, err := r.v.Open("purpose", c.nonce, c.ciphertext)
		if got != nil || err == nil || err.Error() != want.Error() {
			t.Errorf("%s: Open returned %v, want the one open error and no bytes", name, err)
		}
	}
}

func TestMovedOrRenamedRowsDoNotOpen(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	one, two := r.sec.New(t, "first value"), r.sec.New(t, "second value")
	a := r.put(t, "project", "p1", "A", one)
	b := r.put(t, "project", "p1", "B", two)
	aNonce, aText := r.row(t, a)
	bNonce, bText := r.row(t, b)
	const set = `UPDATE secrets SET nonce = ?, ciphertext = ? WHERE id = ?`

	var messages []string
	fails := func(name, secretID string) {
		t.Helper()
		got, err := r.v.Get(ctx, secretID)
		if got != "" || err == nil {
			t.Errorf("%s: Get succeeded", name)
			return
		}
		r.sec.AssertAbsent(t, name+" error", []byte(err.Error()))
		messages = append(messages, err.Error())
	}

	r.exec(t, set, aNonce, bText, a)
	r.exec(t, set, bNonce, aText, b)
	fails("swapped ciphertexts, first row", a)
	fails("swapped ciphertexts, second row", b)

	r.exec(t, set, bNonce, bText, a)
	r.exec(t, set, aNonce, aText, b)
	fails("swapped nonces and ciphertexts, first row", a)
	fails("swapped nonces and ciphertexts, second row", b)
	if got, err := r.v.Values(ctx, "project", "p1"); err == nil || got != nil {
		t.Errorf("Values of swapped rows: %d entries, %v; want an error and no map", len(got), err)
	}

	r.exec(t, set, aNonce, aText, a)
	r.exec(t, set, bNonce, bText, b)
	if got, err := r.v.Get(ctx, a); err != nil || got != one {
		t.Fatalf("the restored row does not open: %v", err)
	}

	for _, c := range []struct{ column, changed, original string }{
		{"scope", "member", "project"},
		{"scope_id", "p2", "p1"},
		{"key", "C", "A"},
	} {
		query := `UPDATE secrets SET ` + c.column + ` = ? WHERE id = ?`
		r.exec(t, query, c.changed, a)
		fails("changed "+c.column, a)
		r.exec(t, query, c.original, a)
		if got, err := r.v.Get(ctx, a); err != nil || got != one {
			t.Fatalf("the row does not open after restoring %s: %v", c.column, err)
		}
	}

	for _, m := range messages {
		if m != messages[0] {
			t.Errorf("open errors differ: %q and %q", messages[0], m)
		}
	}
}

func TestEveryPutUsesANewNonce(t *testing.T) {
	r := newRig(t)
	value := r.sec.New(t, "repeated value")

	a := r.put(t, "server", "s", "A", value)
	nonce1, text1 := r.row(t, a)
	r.put(t, "server", "s", "A", value)
	nonce2, text2 := r.row(t, a)
	nonce3, text3 := r.row(t, r.put(t, "server", "s", "B", value))

	if bytes.Equal(nonce1, nonce2) || bytes.Equal(nonce1, nonce3) || bytes.Equal(nonce2, nonce3) {
		t.Error("two Put calls stored the same nonce")
	}
	if bytes.Equal(text1, text2) || bytes.Equal(text1, text3) || bytes.Equal(text2, text3) {
		t.Error("two Put calls stored the same ciphertext")
	}
}

// startDaemon runs the core and vault modules on l and returns what Run returned. A start
// that succeeds is stopped at once by the last module.
func startDaemon(t *testing.T, l platform.Layout) error {
	t.Helper()
	var mods []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderCore || m.Order == daemon.OrderVault {
			mods = append(mods, m)
		}
	}
	if len(mods) != 2 {
		t.Fatalf("%d modules at the core and vault orders, want 2", len(mods))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mods = append(mods, daemon.Module{Name: "zz-probe", Order: 1 << 29, Init: func(d *daemon.Deps) error {
		if _, ok := daemon.Lookup[*vault.Vault](d); !ok {
			return errors.New("the vault is not provided")
		}
		cancel()
		return nil
	}})
	return daemon.Run(ctx, daemon.Options{Layout: l, Geteuid: func() int { return 1000 }}, mods)
}

func daemonLayout(dir string) platform.Layout {
	logs := filepath.Join(dir, "logs")
	return platform.Layout{
		Data: dir, DB: filepath.Join(dir, brand.DatabaseFile), Config: filepath.Join(dir, "config.json"),
		Keys: filepath.Join(dir, "keys"), Run: filepath.Join(dir, "run"),
		Logs: logs, Log: filepath.Join(logs, brand.LogFile),
	}
}

func useMasterKey(t *testing.T) masterKey {
	t.Helper()
	k := masterKey(randomBytes(t, 32))
	platform.RegisterMasterKeyProvider(k)
	t.Cleanup(func() { platform.RegisterMasterKeyProvider(nil) })
	return k
}

func TestDaemonStartOpensTheVault(t *testing.T) {
	useMasterKey(t)
	l := daemonLayout(t.TempDir())
	if err := startDaemon(t, l); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := os.Stat(filepath.Join(l.Keys, "vault.key")); err != nil {
		t.Errorf("the start made no data key file: %v", err)
	}
}

func TestDaemonRefusesKeysAwayFromTheDatabase(t *testing.T) {
	useMasterKey(t)
	l := daemonLayout(t.TempDir())
	l.Keys = filepath.Join(t.TempDir(), "keys")
	if err := startDaemon(t, l); err == nil {
		t.Fatal("the daemon started with a keys directory the vault does not use")
	}
}

func TestDamagedKeyFileStopsTheStartAndStays(t *testing.T) {
	k := useMasterKey(t)
	st := newStore(t, k)
	wrap := func(s *secret.Store, purpose string, n int) []byte {
		blob, err := s.Wrap(purpose, randomBytes(t, n))
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	good := wrap(st, "vault", 32)
	flipped := bytes.Clone(good)
	flipped[len(flipped)-1] ^= 1

	type damage struct {
		name    string
		content []byte
		mode    os.FileMode
	}
	cases := []damage{
		{"empty", []byte{}, 0o600},
		{"truncated", good[:len(good)/2], 0o600},
		{"flipped bit", flipped, 0o600},
		{"other purpose", wrap(st, "other", 32), 0o600},
		{"other master key", wrap(newStore(t, randomBytes(t, 32)), "vault", 32), 0o600},
		{"short data key", wrap(st, "vault", 16), 0o600},
	}
	// A mode without read permission stops only an ordinary user on a unix system.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		cases = append(cases, damage{"no permission", good, 0})
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := daemonLayout(t.TempDir())
			if err := os.MkdirAll(l.Keys, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(l.Keys, "vault.key")
			if err := os.WriteFile(path, c.content, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, c.mode); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}

			err = startDaemon(t, l)
			if err == nil || !strings.Contains(err.Error(), "vault.key") {
				t.Fatalf("start: %v, want an error that names the data key file", err)
			}
			after, err := os.Stat(path)
			if err != nil || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
				t.Fatalf("the data key file was touched: %v", err)
			}
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, c.content) {
				t.Errorf("the data key file was changed: %v", err)
			}
		})
	}

	// On every OS: a path that exists and cannot be read as a file.
	t.Run("directory", func(t *testing.T) {
		l := daemonLayout(t.TempDir())
		path := filepath.Join(l.Keys, "vault.key")
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := startDaemon(t, l); err == nil || !strings.Contains(err.Error(), "vault.key") {
			t.Fatalf("start: %v, want an error that names the data key file", err)
		}
		if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
			t.Errorf("the path was replaced: %v", err)
		}
	})
}
