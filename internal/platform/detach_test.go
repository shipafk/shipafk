package platform_test

import (
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
)

func TestF05_C_fakeServiceManagerRecordsDetach(t *testing.T) {
	f := platform.NewFakeServiceManager()
	var d platform.Detacher = f
	spec := platform.DetachSpec{Name: platform.UpdateHelperName(runtime.GOOS), Program: "/opt/bin/daemon", Args: []string{"update-supervise", "/run/update-job.json"}}
	if err := d.StartDetached(spec); err != nil {
		t.Fatalf("StartDetached: %v", err)
	}
	if got := f.Detached(); !reflect.DeepEqual(got, []platform.DetachSpec{spec}) {
		t.Errorf("Detached() = %+v, want [%+v]", got, spec)
	}
	boom := errors.New("spawn refused")
	var seen []platform.DetachSpec
	f.OnDetach(func(s platform.DetachSpec) error {
		seen = append(seen, s)
		return boom
	})
	other := platform.DetachSpec{Name: spec.Name, Program: "/opt/bin/other", Args: []string{"x"}}
	if err := d.StartDetached(other); !errors.Is(err, boom) {
		t.Errorf("StartDetached with a failing hook = %v, want the hook's error", err)
	}
	if !reflect.DeepEqual(seen, []platform.DetachSpec{other}) {
		t.Errorf("hook saw %+v, want [%+v]", seen, other)
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Errorf("Calls() = %+v, want StartDetached kept out of it", calls)
	}
}

func TestF05_C_updateHelperNamePerOS(t *testing.T) {
	if platform.UpdateHelperSuffix != "-update" {
		t.Errorf("UpdateHelperSuffix = %q", platform.UpdateHelperSuffix)
	}
	for goos, want := range map[string]string{
		"linux":   strings.TrimSuffix(brand.SystemdUnit, ".service") + platform.UpdateHelperSuffix + ".service",
		"darwin":  brand.LaunchAgentLabel + platform.UpdateHelperSuffix,
		"windows": brand.ScheduledTaskName + platform.UpdateHelperSuffix,
		"freebsd": "",
	} {
		if got := platform.UpdateHelperName(goos); got != want {
			t.Errorf("UpdateHelperName(%q) = %q, want %q", goos, got, want)
		}
	}
}
