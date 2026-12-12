// Package config reads and writes config.json, the daemon settings file (SPEC 5.3).
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/shipafk/shipafk/internal/brand"
)

// Config is config.json v1: a closed key set (CONFIG-KEYS). Default holds the values a
// fresh install writes; a key missing from the file takes its Default value on Load.
type Config struct {
	WorkspaceRoot string `json:"workspace_root"`
	RelayURL      string `json:"relay_url"`
	UpdateCheck   bool   `json:"update_check"`
	Hosted        bool   `json:"hosted"`
}

// Default returns the v1 defaults for the user whose home directory is home.
func Default(home string) Config {
	return Config{
		WorkspaceRoot: filepath.Join(home, "workspaces"),
		RelayURL:      brand.DefaultRelayURL,
		UpdateCheck:   true,
	}
}

// Load reads path strictly: an unknown key, invalid JSON or a wrong type is an error;
// a missing file is an error that satisfies errors.Is(err, fs.ErrNotExist). A key the file
// omits keeps its Default value, so an old file never turns a setting off by accident.
func Load(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	home, herr := os.UserHomeDir()
	c := Default(home)
	if herr != nil {
		c.WorkspaceRoot = "" // no home to derive it from: only an explicit workspace_root names one
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("config: %s is empty", filepath.Base(path))
		}
		return Config{}, fmt.Errorf("config: %s: %w", filepath.Base(path), err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("config: %s: unexpected data after the object", filepath.Base(path))
	}
	return c, nil
}

// Save writes c to path atomically (temp file in the same directory, then rename) with
// mode 0600, creating missing parent directories with mode 0700.
func Save(path string, c Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*") // created 0600
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}
