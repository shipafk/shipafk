// Export and import of local databases, run as jobs.

package db

// dumpState holds which database has a job running.
type dumpState struct{}

func (*dumpState) close() {}
