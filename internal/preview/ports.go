package preview

import "context"

// Port is one port a project can show, as preview.ports returns it.
type Port struct {
	Port   int    `json:"port"`
	Source string `json:"source"`         // "service:<action id>", "action:<action id>" or "detected"
	Root   string `json:"root,omitempty"` // of a service
}

// portCache keeps the list of each project for a short time.
type portCache struct{}

func (*portCache) close() {}

// Ports lists the local ports of the project.
func (s *Service) Ports(ctx context.Context, projectID string) ([]Port, error) {
	return nil, errUnavailable
}
