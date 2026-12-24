package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/config"
)

func loadText(t *testing.T, text string) (config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Load(path)
}

func TestF32_configIdleStop(t *testing.T) {
	for text, want := range map[string]time.Duration{
		`{}`:                         15 * time.Minute,
		`{"idle_stop_minutes":0}`:    0,
		`{"idle_stop_minutes":30}`:   30 * time.Minute,
		`{"idle_stop_minutes":1440}`: 24 * time.Hour,
	} {
		c, err := loadText(t, text)
		if err != nil || c.IdleStop() != want {
			t.Errorf("%s: IdleStop = %v, %v; want %v", text, c.IdleStop(), err, want)
		}
	}
	for _, text := range []string{`{"idle_stop_minutes":-1}`, `{"idle_stop_minutes":1441}`, `{"idle_stop_minutes":"15"}`} {
		if _, err := loadText(t, text); err == nil {
			t.Errorf("%s: loaded", text)
		}
	}
	if config.Default(t.TempDir()).IdleStopMinutes != nil {
		t.Error("Default sets the idle time")
	}
}

func TestF32_configIdleStopIsKeptBySaveAndLoad(t *testing.T) {
	for _, minutes := range []int{0, 30} {
		path := filepath.Join(t.TempDir(), "config.json")
		c := config.Default(t.TempDir())
		c.IdleStopMinutes = &minutes
		if err := config.Save(path, c); err != nil {
			t.Fatal(err)
		}
		got, err := config.Load(path)
		if err != nil || got.IdleStopMinutes == nil || *got.IdleStopMinutes != minutes {
			t.Errorf("%d minutes were not kept: %v", minutes, err)
		}
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.Save(path, config.Default(t.TempDir())); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), "idle_stop_minutes") {
		t.Errorf("an unset idle time was written: %v", err)
	}
}
