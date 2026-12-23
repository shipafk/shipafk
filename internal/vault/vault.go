// Package vault keeps secrets encrypted at rest with XChaCha20-Poly1305 and a 24-byte
// random nonce, under a data key that the server's secret store wraps. No type of this
// package prints a value.
//
// The wrapped data key is the file keys/vault.key in the directory of the database. It is
// made once and never replaced: a file that cannot be read or unwrapped is an error.
package vault

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
)

const (
	keysDir     = "keys"
	keyFile     = "vault.key"
	keyPurpose  = "vault"
	serverError = -32000 // PROTOCOL 6.2
)

var (
	// errOpen is the one error of every failed open: it does not say which part was wrong.
	errOpen     = errors.New("vault: the secret cannot be opened")
	errNotFound = &rpc.Error{Code: serverError, DataCode: "not_found", Message: "This secret does not exist."}
)

// Scope says what a secret belongs to: "server", "member" or "project".
type Scope string

// Secret names one stored secret. It never holds the value.
type Secret struct{ ID, Key string }

// Vault seals values and keeps them in the secrets table. It is safe for concurrent use.
type Vault struct {
	db   *sql.DB
	aead cipher.AEAD
	clk  clock.Clock
	ids  *id.Generator
}

// New returns the vault on db, whose data key st wraps. The first call for a database
// creates the data key.
func New(db *sql.DB, st *secret.Store, clk clock.Clock, ids *id.Generator) (*Vault, error) {
	path, err := keyPath(db)
	if err != nil {
		return nil, err
	}
	key, err := loadOrCreateKey(st, path)
	defer clear(key)
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("vault: data key file %s holds no usable key", path)
	}
	return &Vault{db: db, aead: aead, clk: clk, ids: ids}, nil
}

// Format keeps the cipher state out of fmt and slog output.
func (*Vault) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "vault.Vault{key hidden}") }

// keyPath is the data key file that belongs to db.
func keyPath(db *sql.DB) (string, error) {
	var file string
	if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file); err != nil {
		return "", fmt.Errorf("vault: find the database file: %w", err)
	}
	if file == "" {
		return "", errors.New("vault: the database has no file to keep the data key beside")
	}
	return filepath.Join(filepath.Dir(file), keysDir, keyFile), nil
}

// loadOrCreateKey unwraps the data key at path, or makes one when there is no file.
func loadOrCreateKey(st *secret.Store, path string) ([]byte, error) {
	blob, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return createKey(st, path)
	}
	if err != nil {
		return nil, fmt.Errorf("vault: read data key file %s: %w", path, err)
	}
	key, err := st.Unwrap(keyPurpose, blob)
	if err != nil {
		return nil, fmt.Errorf("vault: data key file %s cannot be unwrapped: %w", path, err)
	}
	if len(key) != chacha20poly1305.KeySize {
		clear(key)
		return nil, fmt.Errorf("vault: data key file %s does not hold a data key", path)
	}
	return key, nil
}

// createKey makes a data key and puts its wrapped form at path through a temp file and a
// rename, so that path never holds a partial key.
func createKey(st *secret.Store, path string) ([]byte, error) {
	key := make([]byte, chacha20poly1305.KeySize)
	_, _ = rand.Read(key) // crypto/rand.Read never returns an error; it crashes instead
	blob, err := st.Wrap(keyPurpose, key)
	if err == nil {
		err = writeKey(path, blob)
	}
	if err != nil {
		clear(key)
		return nil, fmt.Errorf("vault: create data key file %s: %w", path, err)
	}
	return key, nil
}

func writeKey(path string, blob []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // there is nothing to remove after the rename
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.Write(blob)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// rowPurpose is the associated data of a secrets row.
func rowPurpose(scope Scope, scopeID, key string) string {
	return string(scope) + "\x00" + scopeID + "\x00" + key
}

// Put stores value under (scope, scopeID, key), replacing what was there, and returns the
// secret's id.
func (v *Vault) Put(ctx context.Context, scope Scope, scopeID, key, value string) (string, error) {
	nonce, ciphertext, err := v.Seal(rowPurpose(scope, scopeID, key), []byte(value))
	if err != nil {
		return "", err
	}
	now := v.clk.Now().UnixMilli()
	var stored string
	err = v.db.QueryRowContext(ctx, `INSERT INTO secrets (id, scope, scope_id, key, nonce, ciphertext, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (scope, scope_id, key) DO UPDATE SET
			nonce = excluded.nonce, ciphertext = excluded.ciphertext, updated_at = excluded.updated_at
		RETURNING id`,
		v.ids.ULID(), string(scope), scopeID, key, nonce, ciphertext, now, now).Scan(&stored)
	if err != nil {
		return "", fmt.Errorf("vault: store secret: %w", err)
	}
	return stored, nil
}

// Get returns the value of the secret with this id.
func (v *Vault) Get(ctx context.Context, id string) (string, error) {
	var scope, scopeID, key string
	var nonce, ciphertext []byte
	err := v.db.QueryRowContext(ctx, `SELECT scope, scope_id, key, nonce, ciphertext FROM secrets WHERE id = ?`, id).
		Scan(&scope, &scopeID, &key, &nonce, &ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNotFound
	}
	if err != nil {
		return "", fmt.Errorf("vault: read secret: %w", err)
	}
	plain, err := v.Open(rowPurpose(Scope(scope), scopeID, key), nonce, ciphertext)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// Values returns every value of one scope, by key. One value that does not open fails the
// whole call.
func (v *Vault) Values(ctx context.Context, scope Scope, scopeID string) (map[string]string, error) {
	rows, err := v.db.QueryContext(ctx, `SELECT key, nonce, ciphertext FROM secrets WHERE scope = ? AND scope_id = ?`,
		string(scope), scopeID)
	if err != nil {
		return nil, fmt.Errorf("vault: read secrets: %w", err)
	}
	defer rows.Close()
	values := map[string]string{}
	for rows.Next() {
		var key string
		var nonce, ciphertext []byte
		if err := rows.Scan(&key, &nonce, &ciphertext); err != nil {
			return nil, fmt.Errorf("vault: read secrets: %w", err)
		}
		plain, err := v.Open(rowPurpose(scope, scopeID, key), nonce, ciphertext)
		if err != nil {
			return nil, err
		}
		values[key] = string(plain)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("vault: read secrets: %w", err)
	}
	return values, nil
}

// Delete removes the secret under (scope, scopeID, key). A secret that is not there is not
// an error.
func (v *Vault) Delete(ctx context.Context, scope Scope, scopeID, key string) error {
	if _, err := v.db.ExecContext(ctx, `DELETE FROM secrets WHERE scope = ? AND scope_id = ? AND key = ?`,
		string(scope), scopeID, key); err != nil {
		return fmt.Errorf("vault: delete secret: %w", err)
	}
	return nil
}

// Seal encrypts plain with a new nonce; purpose is the associated data.
func (v *Vault) Seal(purpose string, plain []byte) (nonce, ciphertext []byte, err error) {
	nonce = make([]byte, chacha20poly1305.NonceSizeX)
	_, _ = rand.Read(nonce) // crypto/rand.Read never returns an error; it crashes instead
	return nonce, v.aead.Seal(nil, nonce, plain, []byte(purpose)), nil
}

// Open decrypts what Seal returned for the same purpose.
func (v *Vault) Open(purpose string, nonce, ciphertext []byte) ([]byte, error) {
	if len(nonce) != chacha20poly1305.NonceSizeX { // the cipher panics on another length
		return nil, errOpen
	}
	plain, err := v.aead.Open(nil, nonce, ciphertext, []byte(purpose))
	if err != nil {
		return nil, errOpen
	}
	return plain, nil
}
