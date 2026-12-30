// Package workspaceapi is the HTTP side of the workspace lifecycle
// (qits-3341): the routes of the Java WorkspaceController that list, read,
// start, stop, delete, recreate and discard a workspace. The role checks are
// the route table's (internal/api); this package adds the desk binding and
// the bodies.
package workspaceapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Lifecycle is what the handlers ask of the lifecycle. *lifecycle.Service is one.
type Lifecycle interface {
	List(ctx context.Context, repositoryID string) ([]lifecycle.Workspace, error)
	ListAll(ctx context.Context, project string) ([]lifecycle.Workspace, error)
	Get(ctx context.Context, id int64) (lifecycle.Workspace, error)
	ActiveProcess(ctx context.Context, id int64) (string, error)
	LiveAgentIDs(ctx context.Context, rowID int64) ([]string, error)
	ProjectOf(ctx context.Context, rowID int64) (string, bool, error)
	Start(ctx context.Context, id int64) (string, error)
	Stop(ctx context.Context, id int64, by string) error
	Delete(ctx context.Context, id int64, by string) error
	Recreate(ctx context.Context, id int64, subject, by string) (lifecycle.Recreation, error)
	Discard(ctx context.Context, id int64, result string) error
	PlacementNodes(ctx context.Context) ([]store.PlacementNode, error)
	SetPlacementNodes(ctx context.Context, names []string, by string) ([]store.PlacementNode, error)
	SameMachine(ctx context.Context, node, before, by string) (int64, error)
	Capacity(ctx context.Context) (lifecycle.Capacity, error)
}

// API is the operations of the workspaces.
type API struct {
	Lifecycle Lifecycle
	// Log is where the container verbs are audited; the default log when nil.
	Log *slog.Logger
}

// bound is the {id} path parameter, a row's number, for an operation that acts
// on the workspace: a bound desk acts only on one whose repository is in its
// project (Java DeskBinding.requireWorkspace). An unknown row is left to the
// operation's 404; a row whose project cannot be resolved counts as another's.
func (a API) bound(ctx context.Context, id int64, err error) (int64, error) {
	if err != nil {
		return 0, calls.NoWorkspace(err)
	}
	if !desk.Bound(ctx) {
		return id, nil
	}
	project, found, err := a.Lifecycle.ProjectOf(ctx, id)
	if err != nil {
		return id, err
	}
	if found && !desk.InProject(ctx, project) {
		return id, calls.Refuse(http.StatusForbidden, desk.OwnProject)
	}
	return id, nil
}

// principal is the caller's name, as Quarkus names a token's principal: upn,
// then preferred_username, then sub. "" when there is none.
func principal(ctx context.Context) string {
	c := auth.ClaimsFrom(ctx)
	if c == nil {
		return ""
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(c.Raw, claims); err == nil {
		for _, k := range []string{"upn", "preferred_username"} {
			if s, ok := claims[k].(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return c.Subject
}

func (a API) listWorkspaces(ctx context.Context, call apigen.ListWorkspacesCall) (apigen.ListWorkspacesAnswer, error) {
	var list []lifecycle.Workspace
	var err error
	if call.HasRepositoryID() { // a blank one names none, and is not "every repository"
		list, err = a.Lifecycle.List(ctx, call.RepositoryID())
	} else {
		list, err = a.Lifecycle.ListAll(ctx, call.Project())
	}
	entries := make([]apigen.Entry1, len(list))
	for i, w := range list {
		entries[i] = apigen.Entry1{Workspace: w}
	}
	return apigen.ListWorkspaces200(apigen.Response8{Entries: entries}), err
}

func (a API) getWorkspace(ctx context.Context, call apigen.GetWorkspaceCall) (none apigen.GetWorkspaceAnswer, _ error) {
	id, err := call.ID()
	if err != nil {
		return none, calls.NoWorkspace(err)
	}
	w, err := a.Lifecycle.Get(ctx, id)
	return apigen.GetWorkspace200(apigen.Response9{Workspace: w}), err
}

func (a API) getWorkspaceActiveProcess(ctx context.Context, call apigen.GetWorkspaceActiveProcessCall) (none apigen.GetWorkspaceActiveProcessAnswer, _ error) {
	id, err := call.ID()
	if err != nil {
		return none, calls.NoWorkspace(err)
	}
	p, err := a.Lifecycle.ActiveProcess(ctx, id)
	return apigen.GetWorkspaceActiveProcess200(apigen.Response3{TechnicalProcessID: nullable(p)}), err
}

func (a API) ensureWorkspaceContainer(ctx context.Context, call apigen.EnsureWorkspaceContainerCall) (none apigen.EnsureWorkspaceContainerAnswer, _ error) {
	raw, err := call.ID()
	id, err := a.bound(ctx, raw, err)
	if err != nil {
		return none, err
	}
	p, err := a.Lifecycle.Start(ctx, id)
	if err != nil {
		return none, err
	}
	w, err := a.Lifecycle.Get(ctx, id)
	return apigen.EnsureWorkspaceContainer200(apigen.Response10{Workspace: w, TechnicalProcessID: nullable(p)}), err
}

// verb runs a container verb on the row and answers the row, its
// affectedAgentIds the live agents read before the verb.
func (a API) verb(ctx context.Context, id int64, name string, run func(ctx context.Context, id int64, by string) error) (none lifecycle.Workspace, _ error) {
	affected, err := a.Lifecycle.LiveAgentIDs(ctx, id)
	if err != nil {
		return none, err
	}
	by := principal(ctx)
	if err := run(ctx, id, by); err != nil {
		return none, err
	}
	a.audit(id, name, by, affected)
	w, err := a.Lifecycle.Get(ctx, id)
	w.AffectedAgentIds = nonNil(affected)
	return w, err
}

func (a API) stopWorkspaceContainer(ctx context.Context, call apigen.StopWorkspaceContainerCall) (none apigen.StopWorkspaceContainerAnswer, _ error) {
	raw, err := call.ID()
	id, err := a.bound(ctx, raw, err)
	if err != nil {
		return none, err
	}
	w, err := a.verb(ctx, id, "stop-container", a.Lifecycle.Stop)
	return apigen.StopWorkspaceContainer200(w), err
}

func (a API) deleteWorkspaceContainer(ctx context.Context, call apigen.DeleteWorkspaceContainerCall) (none apigen.DeleteWorkspaceContainerAnswer, _ error) {
	raw, err := call.ID()
	id, err := a.bound(ctx, raw, err)
	if err != nil {
		return none, err
	}
	w, err := a.verb(ctx, id, "delete-container", a.Lifecycle.Delete)
	return apigen.DeleteWorkspaceContainer200(w), err
}

func (a API) recreateWorkspaceContainer(ctx context.Context, call apigen.RecreateWorkspaceContainerCall) (none apigen.RecreateWorkspaceContainerAnswer, _ error) {
	raw, err := call.ID()
	id, err := a.bound(ctx, raw, err)
	if err != nil {
		return none, err
	}
	affected, err := a.Lifecycle.LiveAgentIDs(ctx, id)
	if err != nil {
		return none, err
	}
	by, subject := principal(ctx), ""
	if c := auth.ClaimsFrom(ctx); c != nil {
		subject = c.Subject
	}
	done, err := a.Lifecycle.Recreate(ctx, id, subject, by)
	if err != nil {
		return none, err
	}
	if done.RequestedAt == nil {
		a.audit(id, "recreate-container", by, affected)
	}
	w, err := a.Lifecycle.Get(ctx, id)
	if done.RequestedAt != nil {
		// Also when the scheduler carried it out since: the answer says what this call did.
		w.RecreateRequestedAt = done.RequestedAt
	}
	return apigen.RecreateWorkspaceContainer200(apigen.Response7{Workspace: w, TechnicalProcessID: nullable(done.ProcessID), AffectedAgentIds: nonNil(affected)}), err
}

var bodies = calls.Bodies{Invalid: func(err error) string {
	return "The request body is not a discard request: " + calls.Cut(err.Error(), 200)
}}

func (a API) discardWorkspace(ctx context.Context, call apigen.DiscardWorkspaceCall) (none apigen.DiscardWorkspaceAnswer, _ error) {
	raw, err := call.ID()
	id, err := a.bound(ctx, raw, err)
	if err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	return apigen.DiscardWorkspace200(apigen.Response11{Success: true}), a.Lifecycle.Discard(ctx, id, b.Result)
}

// placementNodes is the list as the API answers it.
func placementNodes(list []store.PlacementNode) apigen.PlacementNodes {
	out := apigen.PlacementNodes{Nodes: make([]apigen.PlacementNode, len(list))}
	for i, n := range list {
		out.Nodes[i] = apigen.PlacementNode{Name: n.Name, Position: n.Position, AddedAt: n.AddedAt.UTC(), AddedBy: n.AddedBy}
	}
	return out
}

func (a API) listPlacementNodes(ctx context.Context, _ apigen.ListPlacementNodesCall) (none apigen.ListPlacementNodesAnswer, _ error) {
	list, err := a.Lifecycle.PlacementNodes(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListPlacementNodes200(placementNodes(list)), nil
}

// getWorkspaceCapacity is how many more workspaces can start now (qits-5341): the desk's capacity.
func (a API) getWorkspaceCapacity(ctx context.Context, _ apigen.GetWorkspaceCapacityCall) (none apigen.GetWorkspaceCapacityAnswer, _ error) {
	c, err := a.Lifecycle.Capacity(ctx)
	if err != nil {
		return none, err
	}
	out := apigen.WorkspaceCapacity{SlotType: "WORKSPACE", MemoryMb: int32(c.MemoryMb), Grantable: int32(c.Grantable),
		Held: int32(c.Held), Queued: int32(c.Queued), Targets: make([]apigen.WorkspaceCapacityTarget, len(c.Targets))}
	for i, t := range c.Targets {
		home := apigen.WorkspaceCapacityTargetHomeLease
		if t.Home == lifecycle.CapacityNode {
			home = apigen.WorkspaceCapacityTargetHomeNode
		}
		out.Targets[i] = apigen.WorkspaceCapacityTarget{Name: t.Name, Home: home, Held: int32(t.Held), Grantable: int32(t.Grantable),
			FreeMb: t.FreeMb, ReleaseReserveMb: t.ReleaseReserveMb, PartitionMb: t.PartitionMb, Detail: t.Detail}
	}
	return apigen.GetWorkspaceCapacity200(out), nil
}

// placementBodies: a body without nodes, or none, empties the list (workspaces placement-nodes clear).
var placementBodies = calls.Bodies{Invalid: func(err error) string {
	return "The request body is no list of placement nodes: " + calls.Cut(err.Error(), 200)
}}

// putPlacementNodes replaces the list. It is the whole platform's, so a desk bound to its project may
// not change it; the platform's delivery desk may.
func (a API) putPlacementNodes(ctx context.Context, call apigen.PutPlacementNodesCall) (none apigen.PutPlacementNodesAnswer, _ error) {
	if desk.Bound(ctx) && !desk.IsPlatform(ctx) {
		return none, calls.Refuse(http.StatusForbidden, "Only the platform's delivery desk may change where workspaces are placed")
	}
	b, err := calls.Body(placementBodies, call.Body)
	if err != nil {
		return none, err
	}
	by := principal(ctx)
	list, err := a.Lifecycle.SetPlacementNodes(ctx, b.Nodes, by)
	if err != nil {
		return none, err
	}
	names := make([]string, len(list))
	for i, n := range list {
		names[i] = n.Name
	}
	log := a.Log
	if log == nil {
		log = slog.Default()
	}
	log.Info("The placement nodes are ["+strings.Join(names, ", ")+"] by "+by, "nodes", names, "by", by)
	return apigen.PutPlacementNodes200(placementNodes(list)), nil
}

var sameMachineBodies = calls.Bodies{Invalid: func(err error) string {
	return "The request body names no node and the name of before: " + calls.Cut(err.Error(), 200)
}}

// sayNodeIsSameMachine is for the same callers as putPlacementNodes.
func (a API) sayNodeIsSameMachine(ctx context.Context, call apigen.SayNodeIsSameMachineCall) (none apigen.SayNodeIsSameMachineAnswer, _ error) {
	if desk.Bound(ctx) && !desk.IsPlatform(ctx) {
		return none, calls.Refuse(http.StatusForbidden, "Only the platform's delivery desk may say which machine a node is")
	}
	b, err := calls.Body(sameMachineBodies, call.Body)
	if err != nil {
		return none, err
	}
	n, err := a.Lifecycle.SameMachine(ctx, b.Node, b.Before, principal(ctx))
	if err != nil {
		return none, err
	}
	return apigen.SayNodeIsSameMachine200(apigen.SameMachine{Node: b.Node, Before: b.Before, Changed: n}), nil
}

// audit is the one line each container verb writes.
func (a API) audit(id int64, verb, by string, affected []string) {
	log := a.Log
	if log == nil {
		log = slog.Default()
	}
	log.Info("Workspace "+strconv.FormatInt(id, 10)+" "+verb+" by "+by+"; affected agents ["+strings.Join(affected, ", ")+"]",
		"workspace", id, "verb", verb, "by", by)
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
