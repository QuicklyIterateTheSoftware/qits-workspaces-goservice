package agentapi

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
)

// The project agents (qits-4851): qits-projects states the ones it wants.

func (a API) listProjectAgents(ctx context.Context, call apigen.ListProjectAgentsCall) (apigen.ListProjectAgentsAnswer, error) {
	out, err := a.Service.ProjectAgentsOf(ctx, call.ProjectID())
	return apigen.ListProjectAgents200(out), err
}

func (a API) putProjectAgents(ctx context.Context, call apigen.PutProjectAgentsCall) (none apigen.PutProjectAgentsAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	if strings.TrimSpace(b.RepositoryID) == "" && strings.TrimSpace(b.ProjectSlug) != "" && strings.TrimSpace(b.RepositoryName) != "" {
		if b.RepositoryID, err = repositoryKey("", b.ProjectSlug, b.RepositoryName); err != nil {
			return none, err
		}
	}
	want := agents.ProjectAgents{ProjectSlug: b.ProjectSlug, RepositoryID: b.RepositoryID}
	for _, w := range b.Agents {
		// The two enums are read as texts: the refusal of another value names the agent.
		state, err := calls.Member[string](bodies, w.State, "ProjectAgent", "agents.state")
		if err != nil {
			return none, err
		}
		kind, err := calls.Member[string](bodies, w.Token.Kind, "ProjectAgentToken", "agents.token.kind")
		if err != nil {
			return none, err
		}
		want.Agents = append(want.Agents, agents.ProjectAgent{Name: w.Name, Surface: w.Surface, Description: w.Description, State: enum.Or(state),
			Token:     agents.ProjectAgentToken{Kind: enum.Or(kind), Context: w.Token.Context, Entity: w.Token.Entity},
			SessionID: w.SessionID})
	}
	out, err := a.Service.WantProjectAgents(ctx, call.ProjectID(), want)
	return apigen.PutProjectAgents200(out), err
}
