//go:build !windows

package darwin_test

import (
	"testing"

	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/darwin"
)

func TestF05_C_darwinStartDetachedRefusesARelativeProgramAndSpawnsAnAbsoluteOne(t *testing.T) {
	var m platform.Detacher = darwin.NewServiceManager(darwin.Config{})
	name := platform.UpdateHelperName("darwin")
	if err := m.StartDetached(platform.DetachSpec{Name: name, Program: "sh", Args: []string{"-c", "exit 0"}}); err == nil {
		t.Error("a relative program was started")
	}
	if err := m.StartDetached(platform.DetachSpec{Name: name, Program: "/bin/sh", Args: []string{"-c", "exit 0"}}); err != nil {
		t.Errorf("StartDetached(/bin/sh): %v", err)
	}
}
