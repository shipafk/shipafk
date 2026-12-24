// The write unlock: a short time in which one member may write over one connection.

package db

// unlockTable holds the unlocks that are running, in memory only.
type unlockTable struct{}

func (*unlockTable) close() {}
