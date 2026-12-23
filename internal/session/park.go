package session

// parkState is what parking and resuming after a restart keep in memory. Until they are
// built, no session is parked, resumed or archived.
type parkState struct{}
