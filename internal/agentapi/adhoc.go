package agentapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// The ad-hoc agents' API (qits-4755): a person creates and runs agents in a
// workspace on their own machine. The caller is the leader; each verb reaches
// only their own agents, and no answer holds a secret.

// credentialCLI is the credential_type of a person's own CLI sign-in.
const credentialCLI = "cli"

const (
	// CodeAdhocPersonOnly refuses a caller that is not a person's own sign-in.
	CodeAdhocPersonOnly = "ADHOC_PERSON_ONLY"
	adhocPersonOnly     = "Only a person signed in with the qits CLI may lead ad-hoc agents."
)

// person is the caller's subject when the token is a person's own CLI
// sign-in, else "": no agent, desk, service, browser session or delegated
// token, as qits-system asks of whoever claims an ad-hoc lease.
func person(ctx context.Context) string {
	c := auth.ClaimsFrom(ctx)
	if c == nil || c.CredentialType != credentialCLI || c.ContextKind != "" || len(c.Act) > 0 || c.HasRole(auth.RoleSystem) {
		return ""
	}
	return strings.TrimSpace(c.Subject)
}

// leader is the person who calls; everyone else is refused.
func leader(ctx context.Context) (string, error) {
	p := person(ctx)
	if p == "" {
		return "", &lifecycle.Refusal{Status: http.StatusForbidden, Code: CodeAdhocPersonOnly, Message: adhocPersonOnly}
	}
	return p, nil
}

// adminLeader is leader for an operation that starts the agent: a leader
// starts an admin agent only while they hold qits:admin. An agent's sort never
// changes, so it may be read ahead of the call.
func (a API) adminLeader(ctx context.Context, id string) (string, error) {
	p, err := leader(ctx)
	if err != nil {
		return "", err
	}
	v, err := a.Service.AdhocAgent(ctx, p, id)
	if err != nil {
		return "", err
	}
	return p, agents.MayUseAdmin(v.Admin, auth.ClaimsFrom(ctx))
}

func (a API) listAdhocAgents(ctx context.Context, _ apigen.ListAdhocAgentsCall) (none apigen.ListAdhocAgentsAnswer, _ error) {
	p, err := leader(ctx)
	if err != nil {
		return none, err
	}
	list, err := a.Service.AdhocAgents(ctx, p)
	return apigen.ListAdhocAgents200(apigen.AdhocAgentList{Agents: list}), err
}

func (a API) createAdhocAgent(ctx context.Context, call apigen.CreateAdhocAgentCall) (none apigen.CreateAdhocAgentAnswer, _ error) {
	p, err := leader(ctx)
	if err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	wanted, err := calls.Member[string](bodies, b.Harness, "CreateAdhocAgentRequest", "harness")
	if err != nil {
		return none, err
	}
	admin := enum.Or(b.Admin)
	if err := agents.MayUseAdmin(admin, auth.ClaimsFrom(ctx)); err != nil { // leader checked that it is a person
		return none, err
	}
	if err := required("projectId", b.ProjectID); err != nil {
		return none, err
	}
	if strings.TrimSpace(b.WorkID) != "" {
		if err := workItem(&b.WorkID); err != nil {
			return none, err
		}
	}
	harness, err := harnessOf(wanted)
	if err != nil {
		return none, err
	}
	v, err := a.Service.CreateAdhoc(ctx, agents.AdhocRequest{Leader: p, By: principal(ctx), ProjectID: b.ProjectID,
		Name: b.Name, Workspace: b.WorkspaceID, WorkID: b.WorkID, Harness: harness, Admin: admin})
	return apigen.CreateAdhocAgent200(v), err
}

func (a API) getAdhocAgent(ctx context.Context, call apigen.GetAdhocAgentCall) (none apigen.GetAdhocAgentAnswer, _ error) {
	p, err := leader(ctx)
	if err != nil {
		return none, err
	}
	v, err := a.Service.AdhocAgent(ctx, p, call.ID())
	return apigen.GetAdhocAgent200(v), err
}

func (a API) startAdhocAgent(ctx context.Context, call apigen.StartAdhocAgentCall) (none apigen.StartAdhocAgentAnswer, _ error) {
	p, err := a.adminLeader(ctx, call.ID())
	if err != nil {
		return none, err
	}
	v, err := a.Service.StartAdhoc(ctx, p, call.ID(), principal(ctx))
	return apigen.StartAdhocAgent200(v), err
}

func (a API) stopAdhocAgent(ctx context.Context, call apigen.StopAdhocAgentCall) (none apigen.StopAdhocAgentAnswer, _ error) {
	p, err := leader(ctx)
	if err != nil {
		return none, err
	}
	v, err := a.Service.StopAdhoc(ctx, p, call.ID(), principal(ctx))
	return apigen.StopAdhocAgent200(v), err
}

func (a API) replaceAdhocAgent(ctx context.Context, call apigen.ReplaceAdhocAgentCall) (none apigen.ReplaceAdhocAgentAnswer, _ error) {
	p, err := a.adminLeader(ctx, call.ID())
	if err != nil {
		return none, err
	}
	force, err := forced(ctx)
	if err != nil {
		return none, err
	}
	v, err := a.Service.ReplaceAdhoc(ctx, p, call.ID(), force, principal(ctx))
	return apigen.ReplaceAdhocAgent200(v), err
}

// forced is the call's force, false when left out. It is read as strconv reads it, as its callers
// know it: 1 and t are true, and tRuE is refused.
func forced(ctx context.Context) (bool, error) {
	v := calls.QueryText(ctx, "force")
	if v == "" {
		return false, nil
	}
	force, err := strconv.ParseBool(v)
	if err != nil {
		return false, badRequest("force must be true or false")
	}
	return force, nil
}

func (a API) removeAdhocAgent(ctx context.Context, call apigen.RemoveAdhocAgentCall) (none apigen.RemoveAdhocAgentAnswer, _ error) {
	p, err := leader(ctx)
	if err != nil {
		return none, err
	}
	force, err := forced(ctx)
	if err != nil {
		return none, err
	}
	v, err := a.Service.RemoveAdhoc(ctx, p, call.ID(), force, principal(ctx))
	return apigen.RemoveAdhocAgent200(v), err
}

// claimAdhocLease and reportAdhocLease are the CLI's side of a lease kept here
// (qits-5350). Who is no person is no holder either, and is refused as such.
func (a API) claimAdhocLease(ctx context.Context, call apigen.ClaimAdhocLeaseCall) (none apigen.ClaimAdhocLeaseAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Lifecycle.ClaimAdhocLease(ctx, call.LeaseID(), person(ctx), b)
	// The spec carries secrets.
	return apigen.ClaimAdhocLease200(v).With("Cache-Control", "no-store"), err
}

func (a API) reportAdhocLease(ctx context.Context, call apigen.ReportAdhocLeaseCall) (none apigen.ReportAdhocLeaseAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	state, err := calls.Member[string](bodies, b.State, "ReportAdhocLeaseRequest", "state")
	if err != nil {
		return none, err
	}
	v, err := a.Lifecycle.ReportAdhocLease(ctx, call.LeaseID(), person(ctx),
		lifecycle.LeaseReport{Claimant: b.Claimant, State: enum.Or(state), Detail: b.Detail, ExitCode: b.ExitCode})
	return apigen.ReportAdhocLease200(v), err
}
