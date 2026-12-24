package service

// The reasons are logged, so they name no service, folder or command.
const (
	reasonKeptUp      = "a service marked keep-alive is running"
	reasonNoMainKnown = "the main checkout of a service cannot be found"
)

// KeepsUp is busy while a service that was marked keep-alive when it was started is running,
// or waits for its restart after a crash, in the main checkout of its project. It is what the
// idle stop of a hosted server asks, so it is busy too when it cannot find out.
func (s *Service) KeepsUp() (reason string, busy bool) {
	for _, p := range s.sup.table().marked() {
		main, err := s.sup.cfg.Git.Resolve(s.sup.ctx, p.projectID, "main")
		if err != nil {
			return reasonNoMainKnown, true
		}
		if p.workdir == main.Dir {
			return reasonKeptUp, true
		}
	}
	return "", false
}

// marked returns the places of the marked services that are running. A unit keeps the state
// running while it waits for a restart.
func (t *table) marked() []place {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []place
	for p, u := range t.units {
		if u.resolved.KeepAlive && u.state == stateRunning && !closed(u.done) {
			out = append(out, p)
		}
	}
	return out
}
