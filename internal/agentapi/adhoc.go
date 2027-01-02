package agentapi

import (
	"context"
	"net/http"
	"slices"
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
// only their own agents, and no answer holds a secret. An admin agent has the
// verbs that need nothing of that machine, in its own workspace (qits-5614).

// credentialCLI is the credential_type of a person's own CLI sign-in.
const credentialCLI = "cli"

const (
	// CodeAdhocPersonOnly refuses a caller that is not a person's own sign-in.
	CodeAdhocPersonOnly = "ADHOC_PERSON_ONLY"
	adhocPersonOnly     = "Only a person signed in with the qits CLI, or an admin agent in its own ad-hoc workspace, may use ad-hoc agents."

	// CodeCLITooOld refuses a start by a CLI that looks for the lease at qits-system.
	CodeCLITooOld = "CLI_TOO_OLD"
	cliTooOld     = "This qits is too old for ad-hoc workspaces. Run `qits update`, then start the agent again. " +
		"Its files and conversations are still there."
)

// firstCLI is 2026.1226.21308, the first CLI that claims a lease here and the
// first that says its version.
var firstCLI = []uint64{2026, 1226, 21308}

// person is the caller's subject when the token is a person's own CLI
// sign-in, else "": no agent, desk, service, browser session or delegated
// token.
func person(ctx context.Context) string {
	if c := auth.ClaimsFrom(ctx); c == nil || c.CredentialType != credentialCLI {
		return ""
	}
	return anyPerson(ctx)
}

// anyPerson is person for a browser session too.
func anyPerson(ctx context.Context) string {
	c := auth.ClaimsFrom(ctx)
	if c == nil || c.ContextKind != "" || len(c.Act) > 0 || c.HasRole(auth.RoleSystem) {
		return ""
	}
	return strings.TrimSpace(c.Subject)
}

// caller is the admin agent that calls, else the person that person finds.
// Replace and the lease calls do not ask here: they are the machine's side.
func (a API) caller(ctx context.Context, person func(context.Context) (string, error)) (agents.AdhocCaller, error) {
	by, isAgent, err := a.Service.AdhocAdminAgent(ctx, auth.ClaimsFrom(ctx))
	if err != nil || isAgent {
		return by, err
	}
	p, err := person(ctx)
	return agents.AdhocPerson(p), err
}

// leader is the person who calls; everyone else is refused.
func leader(ctx context.Context) (string, error) { return leading(person(ctx)) }

// endingLeader is leader for a stop or a removal, which needs nothing of the
// leader's machine: they may ask in the browser too (qits-5586), where they may
// already prompt the agent.
func endingLeader(ctx context.Context) (string, error) { return leading(anyPerson(ctx)) }

func leading(p string) (string, error) {
	if p == "" {
		return "", &lifecycle.Refusal{Status: http.StatusForbidden, Code: CodeAdhocPersonOnly, Message: adhocPersonOnly}
	}
	return p, nil
}

// startingLeader is leader for an operation that asks for a lease: it refuses
// a CLI that could not claim it. An old one may still list, stop and remove.
func startingLeader(ctx context.Context) (string, error) {
	p, err := leader(ctx)
	if err == nil && tooOld(calls.Header(ctx, "User-Agent")) {
		return "", &lifecycle.Refusal{Status: http.StatusUpgradeRequired, Code: CodeCLITooOld, Message: cliTooOld}
	}
	return p, err
}

// tooOld tells whether a User-Agent is an older CLI's than firstCLI. A version
// that is no release's (qits/dev) is a build from source, so a new one.
func tooOld(userAgent string) bool {
	version, says := strings.CutPrefix(userAgent, "qits/")
	if !says {
		return true
	}
	version, _, _ = strings.Cut(version, " ")
	var parts []uint64
	for _, p := range strings.Split(version, ".") {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return false
		}
		parts = append(parts, n)
	}
	return len(parts) == len(firstCLI) && slices.Compare(parts, firstCLI) < 0
}

// mayStart tells whether by may start the agent: a leader starts an admin agent
// only while they hold qits:admin. An agent's sort never changes, so it may be
// read ahead of the call.
func (a API) mayStart(ctx context.Context, by agents.AdhocCaller, id string) error {
	v, err := a.Service.AdhocAgent(ctx, by, id)
	if err != nil {
		return err
	}
	return agents.MayUseAdmin(v.Admin, auth.ClaimsFrom(ctx))
}

func (a API) listAdhocAgents(ctx context.Context, _ apigen.ListAdhocAgentsCall) (none apigen.ListAdhocAgentsAnswer, _ error) {
	p, err := a.caller(ctx, leader)
	if err != nil {
		return none, err
	}
	list, err := a.Service.AdhocAgents(ctx, p)
	return apigen.ListAdhocAgents200(apigen.AdhocAgentList{Agents: list}), err
}

func (a API) createAdhocAgent(ctx context.Context, call apigen.CreateAdhocAgentCall) (none apigen.CreateAdhocAgentAnswer, _ error) {
	b, bodyErr := calls.Body(bodies, call.Body)
	nodes := bodyErr == nil && b.Home == apigen.WorkspaceHomeNodes
	var p agents.AdhocCaller
	var err error
	if nodes {
		sub, leadErr := endingLeader(ctx)
		if leadErr != nil {
			return none, leadErr
		}
		p = agents.AdhocPerson(sub)
	} else {
		p, err = a.caller(ctx, startingLeader)
		if err != nil {
			return none, err
		}
	}
	if bodyErr != nil {
		return none, bodyErr
	}
	wanted, err := calls.Member[string](bodies, b.Harness, "CreateAdhocAgentRequest", "harness")
	if err != nil {
		return none, err
	}
	admin := enum.Or(b.Admin)
	if nodes && admin {
		return none, &lifecycle.Refusal{Status: http.StatusForbidden, Code: agents.CodeAdhocAdminOnly,
			Message: "Node-hosted ad-hoc agents cannot be admin agents."}
	}
	if err := agents.MayUseAdmin(admin, auth.ClaimsFrom(ctx)); err != nil { // caller checked who asks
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
	v, err := a.Service.CreateAdhoc(ctx, agents.AdhocRequest{Caller: p, By: principal(ctx), ProjectID: b.ProjectID,
		Name: b.Name, Workspace: b.WorkspaceID, WorkID: b.WorkID, Harness: harness, Admin: admin, Home: b.Home.String()})
	return apigen.CreateAdhocAgent200(v), err
}

func (a API) getAdhocAgent(ctx context.Context, call apigen.GetAdhocAgentCall) (none apigen.GetAdhocAgentAnswer, _ error) {
	p, err := a.caller(ctx, leader)
	if err != nil {
		return none, err
	}
	v, err := a.Service.AdhocAgent(ctx, p, call.ID())
	return apigen.GetAdhocAgent200(v), err
}

func (a API) startAdhocAgent(ctx context.Context, call apigen.StartAdhocAgentCall) (none apigen.StartAdhocAgentAnswer, _ error) {
	p, err := a.caller(ctx, startingLeader)
	if err != nil {
		sub := anyPerson(ctx)
		if sub == "" {
			return none, err
		}
		candidate := agents.AdhocPerson(sub)
		nodeNonAdmin, checkErr := a.Service.IsNodeNonAdminAdhoc(ctx, candidate, call.ID())
		if checkErr != nil || !nodeNonAdmin {
			return none, err
		}
		p = candidate
	}
	if err := a.mayStart(ctx, p, call.ID()); err != nil {
		return none, err
	}
	v, err := a.Service.StartAdhoc(ctx, p, call.ID(), principal(ctx))
	return apigen.StartAdhocAgent200(v), err
}

func (a API) stopAdhocAgent(ctx context.Context, call apigen.StopAdhocAgentCall) (none apigen.StopAdhocAgentAnswer, _ error) {
	p, err := a.caller(ctx, endingLeader)
	if err != nil {
		return none, err
	}
	v, err := a.Service.StopAdhoc(ctx, p, call.ID(), call.Command(), principal(ctx))
	return apigen.StopAdhocAgent200(v), err
}

func (a API) replaceAdhocAgent(ctx context.Context, call apigen.ReplaceAdhocAgentCall) (none apigen.ReplaceAdhocAgentAnswer, _ error) {
	person, err := startingLeader(ctx)
	if err != nil {
		return none, err
	}
	p := agents.AdhocPerson(person)
	if err := a.mayStart(ctx, p, call.ID()); err != nil {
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
	p, err := a.caller(ctx, endingLeader)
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

func (a API) resolveAdhocRemoval(ctx context.Context, call apigen.ResolveAdhocRemovalCall) (none apigen.ResolveAdhocRemovalAnswer, _ error) {
	p, err := a.caller(ctx, endingLeader)
	if err != nil {
		return none, err
	}
	v, err := a.Service.ResolveAdhoc(ctx, p, call.ID(), principal(ctx))
	return apigen.ResolveAdhocRemoval200(v), err
}

func (a API) keepAdhocAgent(ctx context.Context, call apigen.KeepAdhocAgentCall) (none apigen.KeepAdhocAgentAnswer, _ error) {
	p, err := a.caller(ctx, endingLeader)
	if err != nil {
		return none, err
	}
	v, err := a.Service.KeepAdhoc(ctx, p, call.ID())
	return apigen.KeepAdhocAgent200(v), err
}

func (a API) listAdhocTransitionTargets(ctx context.Context, call apigen.ListAdhocTransitionTargetsCall) (none apigen.ListAdhocTransitionTargetsAnswer, _ error) {
	p, err := a.caller(ctx, endingLeader)
	if err != nil {
		return none, err
	}
	targets, err := a.Service.ListAdhocTransitionTargets(ctx, p, auth.ClaimsFrom(ctx), call.ID())
	if err != nil {
		return none, err
	}
	if targets == nil {
		targets = []apigen.AgentTransitionTarget{}
	}
	return apigen.ListAdhocTransitionTargets200(apigen.AgentTransitionTargets{Targets: targets}), nil
}

func (a API) transitionAdhocAgent(ctx context.Context, call apigen.TransitionAdhocAgentCall) (none apigen.TransitionAdhocAgentAnswer, _ error) {
	p, err := a.caller(ctx, endingLeader)
	if err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	var target agents.TransitionTargetRequest
	var reason string
	if b != nil {
		reason = b.Reason
		rawTarget := strings.TrimSpace(b.Target)
		hasHarness := b.Harness != nil && !b.Harness.IsZero()
		if rawTarget != "" && hasHarness {
			return none, badRequest("Specify either target or harness, not both.")
		}
		if rawTarget != "" {
			parsed, err := agents.ParseTransitionTarget(rawTarget)
			if err != nil {
				return none, badRequest(err.Error())
			}
			target = parsed
		} else if hasHarness {
			raw := b.Harness.String()
			h, err := harnessOf(&raw)
			if err != nil {
				return none, err
			}
			target = agents.HarnessTransitionTarget(h)
		}
	}
	v, err := a.Service.TransitionAdhoc(ctx, p, auth.ClaimsFrom(ctx), call.ID(), target, reason, principal(ctx))
	return apigen.TransitionAdhocAgent200(v), err
}

func (a API) cancelAdhocTransition(ctx context.Context, call apigen.CancelAdhocTransitionCall) (none apigen.CancelAdhocTransitionAnswer, _ error) {
	p, err := a.caller(ctx, endingLeader)
	if err != nil {
		return none, err
	}
	v, err := a.Service.CancelAdhocTransition(ctx, p, call.ID())
	return apigen.CancelAdhocTransition200(v), err
}

// claimAdhocLease and reportAdhocLease are the CLI's side of a lease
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

// listRemovedAdhocLeases tells the leader's CLI which files it may delete.
func (a API) listRemovedAdhocLeases(ctx context.Context, call apigen.ListRemovedAdhocLeasesCall) (none apigen.ListRemovedAdhocLeasesAnswer, _ error) {
	p, err := leader(ctx)
	if err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Lifecycle.RemovedAdhocLeases(ctx, p, b)
	return apigen.ListRemovedAdhocLeases200(v), err
}
