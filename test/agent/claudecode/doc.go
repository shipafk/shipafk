// Package claudecode checks how the real, unmodified Claude Code behaves in a terminal
// with hooks. Its tests run only under the agent build tag:
//
//	go test -count=1 -tags=agent -v ./test/agent/claudecode/...
//
// They need Claude Code on PATH, signed in by the person who runs them, and they use a
// little of that person's plan. Without the tag the package has no tests.
package claudecode
