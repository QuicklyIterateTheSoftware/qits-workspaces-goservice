package agentapi

import (
	"context"
	"strings"
	"time"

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
		// The two enums, and an instant, are read as texts: another value, or no text at all, is wrong with this agent
		// alone, which the service skips.
		state, _ := calls.Member[string](bodies, w.State, "ProjectAgent", "agents.state")
		kind, _ := calls.Member[string](bodies, w.Token.Kind, "ProjectAgentToken", "agents.token.kind")
		var end *agents.EndSession
		if w.EndSession != nil {
			at, _ := calls.Member[time.Time](bodies, w.EndSession.AskedAt, "EndSession", "agents.endSession.askedAt")
			end = &agents.EndSession{SessionID: w.EndSession.SessionID, AskedAt: enum.Or(at), Force: enum.Or(w.EndSession.Force)}
		}
		harness, err := calls.Member[string](bodies, w.Harness, "ProjectAgent", "agents.harness")
		if err != nil {
			wrong := string(w.Harness) // which is not the same as left out
			harness = &wrong
		}
		want.Agents = append(want.Agents, agents.ProjectAgent{Name: w.Name, Surface: w.Surface, Description: w.Description, State: enum.Or(state),
			Token:     agents.ProjectAgentToken{Kind: enum.Or(kind), Context: w.Token.Context, Entity: w.Token.Entity},
			SessionID: w.SessionID, Harness: enum.Or(harness), Model: enum.Or(w.Model), Effort: enum.Or(w.Effort), EndSession: end})
	}
	out, err := a.Service.WantProjectAgents(ctx, call.ProjectID(), want)
	return apigen.PutProjectAgents200(out), err
}
