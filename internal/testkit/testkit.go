// Package testkit holds the helpers that tests across this module share. Only _test.go
// files import it. It uses no package-level state: every helper hangs off a value the
// test creates or off the testing.TB it is given, so nothing leaks from one test to the
// next.
//
// Rules this module's tests follow, and the kit supports:
//
//   - OS-specific tests live in GOOS-suffixed files (name_windows_test.go,
//     name_linux_test.go) or behind a build constraint. No test calls t.Skip, so every
//     leg of the gate runs the same list of tests.
//   - A test that needs an external program (git, gh, rg, a package manager) puts a
//     stub of it on PATH (StubTool, UsePath) or runs a helper process (HelperMain,
//     HelperCommand). It never depends on the tool installed on the machine.
//   - Child processes belong to the test that started them: HelperCommand kills the
//     helper and its children when the test ends. No test starts servers, services or
//     background processes outside itself.
//   - Fixture secrets are registered with Secrets so that the log scan of SPEC 8.3
//     (Capture.AssertNoSecrets, Secrets.AssertAbsent) can prove none of them reaches a
//     log, error or event. Register the first secret a test uses, not the last.
//     Secrets.New makes values that start with FixturePrefix, which a scan of whole
//     test runs can search for.
//   - Protocol vectors and fixtures come from Vector and Fixture, read from the
//     repository's protocol directory.
package testkit

// Reporter is the part of testing.TB the assertions use. Any testing.TB satisfies it; the
// kit's own tests pass a recorder to check what a failure reports.
type Reporter interface {
	Helper()
	Errorf(format string, args ...any)
}
