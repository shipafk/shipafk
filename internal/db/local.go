// Local databases: one container per entry of the project file.

package db

// localState holds which local databases are in use and when they were last used.
type localState struct{}

func (*localState) close() {}
