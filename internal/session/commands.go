package session

import (
	"context"
	"encoding/json"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/rpc"
)

const maxCommands = 500

type commandView struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
}

// handleCommands serves agent.commands: what the calling member may type after a slash in a
// project, as many as fit one frame.
func (s *Service) handleCommands(ctx context.Context, req *rpc.Request) (any, error) {
	c, err := requestCaller(req)
	if err != nil {
		return nil, err
	}
	var p struct {
		Agent     string `json:"agent"`
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	adapter, ok := s.cfg.Agents(p.Agent)
	if !ok {
		return nil, errNoAgent
	}
	project, err := s.loadProject(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	env, err := s.cfg.Auth.MemberEnv(ctx, c.MemberID())
	if err != nil {
		return nil, err
	}
	out := struct {
		Commands []commandView `json:"commands"`
	}{[]commandView{}}
	room := frameMax - envelope - 64
	list := adapter.Commands(project.Dir, env)
	// The agent's own commands come first, so that they are there even in a cut list.
	for _, own := range []bool{true, false} {
		for _, k := range list {
			if (k.Source == agent.CommandOfAgent) != own {
				continue
			}
			v := commandView{k.Name, k.Description, string(k.Source)}
			b, err := json.Marshal(v)
			if err != nil {
				return nil, errParams
			}
			if room -= len(b) + 1; room < 0 || len(out.Commands) == maxCommands {
				return out, nil
			}
			out.Commands = append(out.Commands, v)
		}
	}
	return out, nil
}
