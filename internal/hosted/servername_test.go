package hosted_test

import (
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/hosted"
)

func TestF32_B_theWorkspaceGivesTheServerItsName(t *testing.T) {
	for given, want := range map[string]string{
		"":                      "",
		"  Büro & co ":          "Büro & co",
		"line\nbreak":           "",
		"\xff":                  "",
		strings.Repeat("ü", 64): strings.Repeat("ü", 64),
		strings.Repeat("ü", 65): "",
	} {
		t.Setenv(hosted.EnvServerName, given)
		if got := hosted.ServerName(); got != want {
			t.Errorf("%q gives %q, want %q", given, got, want)
		}
	}
}
