package darwin_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/shipafk/shipafk/internal/platform/darwin"
)

// macOS only: the system's own plist parser accepts the generated text and reads the
// same launchd keys. plutil only reads a temporary file; nothing is registered.
func TestF05_A1_plistTextPassesPlutilLintAndConvertsToTheSameKeys(t *testing.T) {
	home := t.TempDir()
	spec := agentSpec(home, "--flag", "two words", `a&b<c>"d'`)
	text, err := darwin.PlistText(spec)
	if err != nil {
		t.Fatalf("PlistText: %v", err)
	}
	path := filepath.Join(t.TempDir(), "agent.plist")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatalf("write plist: %v", err)
	}
	if out, err := exec.Command("/usr/bin/plutil", "-lint", path).CombinedOutput(); err != nil {
		t.Fatalf("plutil -lint: %v\n%s", err, out)
	}
	out, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		t.Fatalf("plutil -convert json: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(out, &raw); err != nil {
		t.Fatalf("plutil json: %v", err)
	}
	if n, ok := raw["ThrottleInterval"].(float64); ok {
		raw["ThrottleInterval"] = int64(n)
	}
	checkAgentPlist(t, raw, spec)
}
