package worktree

// Overlap is another session that changes some of the same files.
type Overlap struct {
	SessionID string   `json:"session_id"`
	Files     []string `json:"files"`
}

// Overlaps returns the sessions that change files this session changes too. Until the
// overlap watcher is built it reports none.
func (s *Service) Overlaps(sessionID string) []Overlap {
	return nil
}
