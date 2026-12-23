package claudecode

import "github.com/shipafk/shipafk/internal/agent"

// EncodeDecision turns a member's decision into the hook reply. It is not available yet
// and returns no bytes.
func (a *Adapter) EncodeDecision(agent.Decision, agent.ApprovalRequest) ([]byte, error) {
	return nil, errNotBuilt
}

// PromptBytes is what to type to submit a prompt. It is not available yet and returns
// nothing.
func (a *Adapter) PromptBytes(string) []byte {
	return nil
}

// InterruptBytes is what to type to interrupt. It is not available yet and returns
// nothing.
func (a *Adapter) InterruptBytes() []byte {
	return nil
}
