package linux_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/platform/linux"
)

// The unit text is generated and checked at run time from the brand constants; no golden
// file holds a product name (F-01 AC4). It is untagged, so it runs on every host.

func TestF05_A1_systemdUnitTextBuiltAtRunTimeValidForUserManager(t *testing.T) {
	text, err := linux.UnitText(unitSpec(userHome, "--flag"), userHome)
	if err != nil {
		t.Fatalf("UnitText: %v", err)
	}
	if !strings.HasSuffix(text, "\n") || strings.ContainsAny(text, "\r\x00") {
		t.Errorf("unit text must end with a newline and hold no CR or NUL: %q", text)
	}
	order, sec := parseUnit(t, text)
	if !reflect.DeepEqual(order, []string{"Unit", "Service", "Install"}) {
		t.Fatalf("sections = %v, want [Unit Service Install] once each", order)
	}
	if d := sec["Unit"]["Description"]; len(d) != 1 || !strings.Contains(d[0], brand.Name) {
		t.Errorf("Description = %q, want one line naming %q", d, brand.Name)
	}
	svc := sec["Service"]
	one(t, svc, "Restart", "always")
	one(t, svc, "RestartSec", "2")
	if got, want := execWords(t, svc), []string{daemonPath(userHome), "--flag"}; !slices.Equal(got, want) {
		t.Errorf("ExecStart words = %q, want %q", got, want)
	}
	// A user manager: it is wanted by default.target, and User= or Group= do not apply.
	one(t, sec["Install"], "WantedBy", "default.target")
	for _, k := range []string{"User", "Group"} {
		if len(svc[k]) != 0 {
			t.Errorf("[Service] %s= is not valid in a user unit: %q", k, svc[k])
		}
	}
	if strings.Contains(text, "multi-user.target") {
		t.Error("multi-user.target does not exist in a user manager")
	}
}

func TestF05_A1_unitPathIsExplicitAndIncludesLocalBin(t *testing.T) {
	text, err := linux.UnitText(unitSpec(userHome), userHome)
	if err != nil {
		t.Fatalf("UnitText: %v", err)
	}
	_, sec := parseUnit(t, text)
	path, ok := environment(t, sec["Service"])["PATH"]
	if !ok {
		t.Fatal("no PATH in Environment: a user service does not inherit the login shell PATH")
	}
	elems := strings.Split(path, ":")
	for _, want := range []string{userHome + "/.local/bin", "/usr/bin"} {
		if !slices.Contains(elems, want) {
			t.Errorf("PATH %q lacks %q", path, want)
		}
	}
	for _, e := range elems {
		if !strings.HasPrefix(e, "/") || strings.ContainsAny(e, "~$%") {
			t.Errorf("PATH element %q must be an absolute, already expanded directory", e)
		}
	}
}

func TestF05_A1_unitQuotesPathsWithSpacesAndSpecifiers(t *testing.T) {
	// A home or argument holding spaces, quotes, backslashes, % or $ must come back from
	// systemd's parser unchanged: no specifier or variable is expanded, no word splits.
	h := `/home/a b%h$X`
	args := []string{"--name", "x y", "%t", "$HOME", `"quoted"`, `back\slash`, ";", "--x=%n"}
	spec := unitSpec(h, args...)
	spec.Program += ` "q" %n`
	text, err := linux.UnitText(spec, h)
	if err != nil {
		t.Fatalf("UnitText: %v", err)
	}
	_, sec := parseUnit(t, text)
	want := append([]string{spec.Program}, args...)
	if got := execWords(t, sec["Service"]); !slices.Equal(got, want) {
		t.Errorf("ExecStart words = %q, want %q", got, want)
	}
	if path := environment(t, sec["Service"])["PATH"]; !slices.Contains(strings.Split(path, ":"), h+"/.local/bin") {
		t.Errorf("PATH %q lacks the home directory %q verbatim", path, h+"/.local/bin")
	}
}

func TestF05_A1_unitTextRefusesInjectionAndRelativePaths(t *testing.T) {
	cases := []struct {
		name  string
		spec  platform.ServiceSpec
		home  string
		wantE bool
	}{
		{"newline in program", platform.ServiceSpec{Name: brand.SystemdUnit, Program: "/bin/d\nExecStartPost=/bin/evil"}, userHome, true},
		{"newline in argument", unitSpec(userHome, "ok", "x\n[Service]\nExecStartPost=/bin/evil"), userHome, true},
		{"carriage return in argument", unitSpec(userHome, "x\ry"), userHome, true},
		{"NUL in argument", unitSpec(userHome, "x\x00y"), userHome, true},
		{"newline in home", unitSpec(userHome), "/home/al\nice", true},
		{"relative program", platform.ServiceSpec{Name: brand.SystemdUnit, Program: "bin/" + brand.DaemonBinary}, userHome, true},
		{"empty program", platform.ServiceSpec{Name: brand.SystemdUnit}, userHome, true},
		{"relative home", unitSpec(userHome), "home/alice", true},
		{"empty home", unitSpec(userHome), "", true},
	}
	if _, err := linux.UnitText(unitSpec(userHome), userHome); err != nil {
		t.Fatalf("positive control: a plain spec is refused: %v", err)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text, err := linux.UnitText(c.spec, c.home)
			if err == nil {
				t.Fatalf("UnitText succeeded: %q", text)
			}
			if text != "" {
				t.Errorf("UnitText returned text with an error: %q", text)
			}
		})
	}
}

func TestF05_A1_unitTextIsDeterministic(t *testing.T) {
	a, err := linux.UnitText(unitSpec(userHome, "--a", "--b"), userHome)
	if err != nil {
		t.Fatalf("UnitText: %v", err)
	}
	b, err := linux.UnitText(unitSpec(userHome, "--a", "--b"), userHome)
	if err != nil || a != b {
		t.Errorf("same input gave different text or an error: %v\n%q\n%q", err, a, b)
	}
}
