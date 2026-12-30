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
	"regexp"
	"strings"
	"time"
)

// Config is config.json v1: a closed key set (CONFIG-KEYS). Default holds the values a
// fresh install writes; a key missing from the file takes its Default value on Load.
type Config struct {
	WorkspaceRoot string `json:"workspace_root"`
	RelayURL      string `json:"relay_url"`
	UpdateCheck   bool   `json:"update_check"`
	Hosted        bool   `json:"hosted"`

	// MoreRelays holds the relays after RelayURL when relay_url is a list (RELAY-MULTI), in
	// order, unused entries empty; an array keeps Config comparable. Readers use Relays.
	MoreRelays [MaxRelays - 1]string `json:"-"`

	// Features holds the names of the features list, comma-joined, in file order; one string
	// keeps Config comparable. A list without a name is noFeatures. Readers use FeatureNames.
	Features featureList `json:"features,omitempty"`

	// Direct mode (F-04, D-54, D-57), omitted while unset. DirectDomain alone means ACME; it
	// is also the public host of the pairing string's direct URL with certificate files or
	// behind a proxy. A BehindProxyPort of 0 is omitted and loads as the default.
	DirectDomain     string `json:"direct_domain,omitempty"`
	TLSCertFile      string `json:"tls_cert_file,omitempty"`
	TLSKeyFile       string `json:"tls_key_file,omitempty"`
	BehindProxy      bool   `json:"behind_proxy,omitempty"`
	BehindProxyPort  int    `json:"behind_proxy_port,omitempty"`
	ACMEDirectoryURL string `json:"acme_directory_url,omitempty"` // empty: the production Let's Encrypt endpoint

	// IdleStopMinutes is after how many idle minutes a hosted server stops; 0 is never and
	// nil the default. A pointer, so that Save keeps a 0. Readers use IdleStop.
	IdleStopMinutes *int `json:"idle_stop_minutes,omitempty"`
}

// DefaultIdleStopMinutes is the idle time of a hosted server when none is set.
const DefaultIdleStopMinutes = 15

// maxIdleStopMinutes is one day.
const maxIdleStopMinutes = 24 * 60

// IdleStop returns the idle time after which a hosted server stops; 0 means never.
func (c Config) IdleStop() time.Duration {
	minutes := DefaultIdleStopMinutes
	if c.IdleStopMinutes != nil {
		minutes = *c.IdleStopMinutes
	}
	return time.Duration(minutes) * time.Minute
}

// featureName is the form of one entry of features. A name of this form that the program
// does not know is kept: an older daemon must still start.
var featureName = regexp.MustCompile(`^[a-z][a-z0-9:-]*$`)

// featureList is a comma-joined string in Go and an array of names in config.json.
type featureList string

// noFeatures is a list that is there and names nothing. It is not the same as no list.
const noFeatures featureList = ","

// UnmarshalJSON reads an array of names; null keeps the value already there.
func (f *featureList) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	var list []string
	if json.Unmarshal(b, &list) != nil {
		return errors.New("features must be a list of strings")
	}
	for i, name := range list {
		if !featureName.MatchString(name) {
			return fmt.Errorf("features[%d] is not a feature name (%s)", i, featureName)
		}
	}
	*f = featureList(strings.Join(list, ","))
	if len(list) == 0 {
		*f = noFeatures
	}
	return nil
}

// MarshalJSON writes the names as an array.
func (f featureList) MarshalJSON() ([]byte, error) {
	return json.Marshal(Config{Features: f}.FeatureNames())
}

// FeatureNames returns the features list: nil when the file has none, and an empty one when
// it has one that names nothing.
func (c Config) FeatureNames() []string {
	switch c.Features {
	case "":
		return nil
	case noFeatures:
		return []string{}
	}
	return strings.Split(string(c.Features), ",")
}

// DefaultBehindProxyPort is the loopback port behind a reverse proxy when none is set (D-57).
const DefaultBehindProxyPort = 8443

// Validate reports a setting that cannot work: an idle time outside 0..1440 minutes, a
// proxy port outside 1..65535, a certificate file without its key (or the reverse), or
// certificate files behind a proxy (the proxy terminates TLS).
func (c Config) Validate() error {
	switch {
	case c.IdleStopMinutes != nil && (*c.IdleStopMinutes < 0 || *c.IdleStopMinutes > maxIdleStopMinutes):
		return fmt.Errorf("idle_stop_minutes %d is outside 0..%d", *c.IdleStopMinutes, maxIdleStopMinutes)
	case c.BehindProxyPort < 1 || c.BehindProxyPort > 65535:
		return fmt.Errorf("behind_proxy_port %d is outside 1..65535", c.BehindProxyPort)
	case (c.TLSCertFile == "") != (c.TLSKeyFile == ""):
		return errors.New("tls_cert_file and tls_key_file come as a pair")
	case c.BehindProxy && c.TLSCertFile != "":
		return errors.New("behind_proxy cannot be combined with tls_cert_file and tls_key_file: the proxy terminates TLS")
	}
	return nil
}

// Default returns the v1 defaults for the user whose home directory is home.
func Default(home string) Config {
	c := Config{
		WorkspaceRoot:   filepath.Join(home, "workspaces"),
		UpdateCheck:     true,
		BehindProxyPort: DefaultBehindProxyPort,
	}
	c.SetRelays(DefaultRelays()...)
	return c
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
	if err := c.Validate(); err != nil {
		return Config{}, fmt.Errorf("config: %s: %w", filepath.Base(path), err)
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
