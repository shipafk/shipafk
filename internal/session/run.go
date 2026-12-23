package session

import "context"

// runState is what the running agent processes keep in memory.
type runState struct{}

// Prompt types a prompt into the session's agent and returns the number of its user_prompt
// event. byDevice names the device that sent it.
func (s *Service) Prompt(ctx context.Context, id, text, byDevice string) (int64, error) {
	return 0, errUnavailable
}
