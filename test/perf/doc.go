// Package perf measures the server's performance targets on one machine with one command:
//
//	go test -tags=perf -count=1 -v -timeout=10m ./test/perf
//
// The tests have the build tag perf, so neither the unit tests nor the integration tests
// run them. Do not add -race: the race detector changes every number, and the run refuses
// it. The method, the limits of what one machine can show and the tables for results are in
// docs/performance.md. The relay capacity target has its own tool, test/soak.
package perf
