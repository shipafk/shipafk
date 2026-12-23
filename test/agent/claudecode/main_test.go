//go:build agent

package claudecode

import (
	"testing"

	"github.com/shipafk/shipafk/internal/testkit"
)

// hookHelper is the name under which the test binary runs as the hook recorder.
const hookHelper = "hook"

func TestMain(m *testing.M) {
	testkit.HelperMain(m, map[string]testkit.HelperFunc{hookHelper: recordHook})
}
