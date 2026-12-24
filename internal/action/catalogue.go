package action

import (
	"context"

	"github.com/shipafk/shipafk/internal/rpc"
)

// Resolved is one action with everything that decides how and by whom it is run.
type Resolved struct {
	// ID is the id of the project file, or <integration>:<action>.
	ID, Label, Kind, Command string
	Args                     []string // added to the command, each as its own argument
	Environment, EnvFile     string
	Shell                    string // the project file's shell, unresolved
	Port                     int
	Protected                bool // the environment is protected
	RequireCleanMain         bool
	MinRole                  rpc.Role // of the environment; zero when it sets none
}

// Description is what the confirmation of a run shows.
type Description struct {
	Command, Environment, Branch, Commit string
}

// Catalogue returns the actions of the project file of the main checkout and of the
// connected integrations.
func (s *Service) Catalogue(ctx context.Context, projectID string) ([]Resolved, error) {
	return nil, errNotBuilt
}

// Resolve returns one action of the catalogue.
func (s *Service) Resolve(ctx context.Context, projectID, actionID string) (Resolved, error) {
	return Resolved{}, errNotBuilt
}

// Protected refuses a caller of the role role who may not run r. The role that is needed is
// the environment's min_role, else admin for a protected environment, else member, and never
// below member.
func Protected(r Resolved, role rpc.Role) error {
	need := r.MinRole
	if need == 0 && r.Protected {
		need = rpc.RoleAdmin
	}
	need = max(need, rpc.RoleMember)
	if role >= need {
		return nil
	}
	return &rpc.Error{Code: -32000, DataCode: "permission_denied", RequiredRole: need.String(), Message: "Your role cannot run this action."}
}

// CheckCleanMain refuses a root that is not the main checkout, on the default branch, clean
// and up to date with its remote, naming the problem.
func (s *Service) CheckCleanMain(ctx context.Context, projectID, root string) error {
	return errNotBuilt
}

// Describe returns the exact command, environment, branch and commit a run of the action in
// root would use.
func (s *Service) Describe(ctx context.Context, projectID, actionID, root string) (Description, error) {
	return Description{}, errNotBuilt
}
