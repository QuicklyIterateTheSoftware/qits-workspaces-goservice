package agents

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// RemovedNotWanted: a project agent its project does not name any more.
const RemovedNotWanted = "NOT_WANTED"

// CodeNameTaken: another agent of the project has the name.
const CodeNameTaken = "AGENT_NAME_TAKEN"

// projectWantedBy is who stops, starts and removes agents as a project's
// statement says.
const projectWantedBy = "qits-projects"

// ProjectAgents is every project agent a project wants (qits-4851): the whole
// list, so one it leaves out is removed.
type ProjectAgents struct {
	ProjectSlug string
	// RepositoryID is the project's wrapper, whose checkout they read: its UUID, or <project>/<name>.
	RepositoryID string
	Agents       []ProjectAgent

	repository store.Repository
}

// ProjectAgent is one agent a project wants.
type ProjectAgent struct {
	Name        string
	Surface     string
	Description string
	// State is RUNNING or STOPPED.
	State string
	Token ProjectAgentToken
	// SessionID is the session a new agent resumes. An agent that is known
	// keeps its own, and an ended one is never resumed.
	SessionID string
	// Harness is what its next new conversation runs on, and a new agent (qits-5859); "" keeps the one it has.
	Harness string
	// Model and Effort are optional overrides for its next new conversation, and a new agent (qits-5888); "" uses the harness default.
	Model  string
	Effort string
	// EndSession asks for a new, empty conversation; nil withdraws that (new_session.go).
	EndSession *EndSession
}

// ProjectAgentToken is what the agent's token is minted with; never a token.
// Context is the project's id, but a refinement session's room; Entity is the
// work item of a refinement session. Both take the readable id too, and are
// kept and minted as UUIDs (technicalToken, tokenChange).
type ProjectAgentToken struct {
	Kind    string
	Context string
	Entity  string
	// entityQualifiedID is Entity's qualified id when the statement named the item by it.
	entityQualifiedID string
}

// kindRefinement is the token kind of a refinement session.
const kindRefinement = "refinement"

const (
	refinerAgentName   = "refiner"
	uiBuilderAgentName = "ui-builder"
)

// renamedProjectAgent returns the counterpart name for bidirectional in-place adoption
// during the ui-builder <-> refiner rename (qits-6153).
func renamedProjectAgent(name string) (string, bool) {
	switch name {
	case refinerAgentName:
		return uiBuilderAgentName, true
	case uiBuilderAgentName:
		return refinerAgentName, true
	default:
		return "", false
	}
}

// ProjectAgentView is a project agent as its project reads it back.
type ProjectAgentView = apigen.ProjectAgentView

var projectAgentName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

func (w ProjectAgents) check() error {
	if strings.TrimSpace(w.ProjectSlug) == "" || strings.TrimSpace(w.RepositoryID) == "" {
		return badRequest("projectSlug and repositoryId are required")
	}
	return nil
}

// check is what is wrong with the entry by itself.
func (a ProjectAgent) check() error {
	switch {
	case !projectAgentName.MatchString(a.Name):
		return badRequest("An agent's name is a lower case letter, then up to 63 of a-z, 0-9 and -")
	case strings.TrimSpace(a.Surface) == "":
		return badRequest("The agent " + a.Name + " needs a surface")
	case a.State != apigen.AgentRunStateRunning.String() && a.State != apigen.AgentRunStateStopped.String():
		return badRequest("The agent " + a.Name + " needs a state: RUNNING or STOPPED")
	case !slices.Contains(lifecycle.ProjectTokenKinds, a.Token.Kind):
		return badRequest("The agent " + a.Name + " needs a token kind of a project agent: " + strings.Join(lifecycle.ProjectTokenKinds, ", "))
	case strings.TrimSpace(a.Token.Context) == "":
		return badRequest("The agent " + a.Name + " needs a token context")
	case (a.Token.Kind == kindRefinement) != (a.Token.Entity != ""):
		return badRequest("A token entity is a refinement session's work item: it names one, and no other agent does")
	case a.Harness != "" && a.Harness != apigen.AgentHarnessClaude.String() && a.Harness != apigen.AgentHarnessAgy.String():
		return badRequest("The agent " + a.Name + " can run on the harness CLAUDE or AGY, not on " + cut(a.Harness, 100))
	case a.EndSession != nil && (a.EndSession.AskedAt.IsZero() || (!a.EndSession.Force && strings.TrimSpace(a.EndSession.SessionID) == "")):
		return badRequest("The agent " + a.Name + " needs an askedAt to end a session, and its sessionId unless it is forced")
	}
	return nil
}

// usable are the entries of want that can be applied, their tokens with the UUIDs. One that cannot be is
// skipped alone (qits-5404): of two with one name that is the later. The error is that ctx is over.
func (s *Service) usable(ctx context.Context, project projectRef, known []store.AgentWorktree, want ProjectAgents) ([]ProjectAgent, error) {
	seen := map[string]bool{}
	var out []ProjectAgent
	for _, a := range want.Agents {
		err := a.check()
		if err == nil && seen[a.Name] {
			err = badRequest("The agent " + a.Name + " is named twice")
		}
		seen[a.Name] = true
		if err == nil {
			err = s.technicalToken(ctx, project, known, &a)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			s.skipped(want, a, err)
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

// skipped says that an entry of a statement is not applied; an agent of its name stays as it is.
func (s *Service) skipped(want ProjectAgents, a ProjectAgent, reason error) {
	s.log().Warn("an agent of a project's statement was skipped; one that is known by the name stays as it is",
		"project", want.ProjectSlug, "name", cut(a.Name, 100), "reason", reason)
}

// technicalToken puts the UUIDs into the token of a, by which rows without a readable id are found, as
// far as they are known. The project may name itself by its slug and an item by qits-123: an item that a
// known agent holds is as it is there, any other is looked up. The item may be of any project
// (tokenProject). One that is not there or that cannot be looked up is an error.
func (s *Service) technicalToken(ctx context.Context, project projectRef, known []store.AgentWorktree, a *ProjectAgent) error {
	if a.Token.Kind != kindRefinement {
		a.Token.Context = tokenContext(a.Token.Kind, a.Token.Context, project)
		return nil
	}
	ref := strings.TrimSpace(a.Token.Entity)
	if uuidShaped.MatchString(ref) {
		a.Token.Entity = strings.ToLower(ref)
		// A row that has the qualified id alone may be the item's.
		if slices.ContainsFunc(known, func(row store.AgentWorktree) bool {
			return row.TokenEntity == nil && row.TokenEntityQualifiedID != nil
		}) {
			q, err := s.workIDs.Name(ctx, ref)
			if err != nil {
				return itemAway(ref, err)
			}
			a.Token.entityQualifiedID = q
		}
		return nil
	}
	if q := workids.Qualified(ref); q != "" {
		if k := slices.IndexFunc(known, func(row store.AgentWorktree) bool {
			return deref(row.TokenEntityQualifiedID) == q && (row.TokenEntity == nil || uuidShaped.MatchString(*row.TokenEntity))
		}); k >= 0 {
			a.Token.Entity, a.Token.entityQualifiedID = strings.ToLower(deref(known[k].TokenEntity)), q
			return nil
		}
		ref = q
	}
	if s.Projects == nil {
		return itemAway(ref, errors.New("qits-projects is not configured"))
	}
	item, found, err := s.Projects.WorkItem(ctx, ref)
	switch {
	case err != nil:
		return itemAway(ref, err)
	case !found:
		return badRequest("The agent " + a.Name + " names a work item that is not there: " + cut(ref, 100))
	}
	a.Token.Entity, a.Token.entityQualifiedID = strings.ToLower(item.ID), item.QualifiedID
	if item.ID == "" {
		// A row that has the UUID alone may be the item's. Else it stays unknown, and nothing needs it.
		var held []string
		for _, row := range known {
			if row.TokenEntity != nil && row.TokenEntityQualifiedID == nil {
				held = append(held, *row.TokenEntity)
			}
		}
		among, err := s.workIDs.Among(ctx, held)
		if err != nil {
			return itemAway(ref, err)
		}
		if id := among[workids.Qualified(item.QualifiedID)]; uuidShaped.MatchString(id) {
			a.Token.Entity = strings.ToLower(id)
		}
	}
	return nil
}

// tokenContext is a token's context with the project named by its UUID, whichever id names it. A
// refinement session's is its room. No context is the project too: a row may leave it out (V0022).
func tokenContext(kind, context string, project projectRef) string {
	c := strings.TrimSpace(context)
	if kind != kindRefinement && (c == "" || strings.EqualFold(c, project.slug) || strings.EqualFold(c, project.id)) {
		return project.id
	}
	return c
}

// tokenChange compares the token a row was given with the one its project states, each of whose ids may
// be of either form. Another token is a new one, for which the old is revoked and the agent started
// again: the same thing said by the other id must not look so (qits-4935).
func tokenChange(a store.AgentWorktree, stated ProjectAgentToken, project projectRef) (newToken, newItem bool) {
	held, item := workids.RefOf(deref(a.TokenEntity), deref(a.TokenEntityQualifiedID)), workids.RefOf(stated.Entity, stated.entityQualifiedID)
	newItem = !held.Is(item) && (!held.IsZero() || !item.IsZero())
	return newItem || deref(a.TokenKind) != stated.Kind ||
		tokenContext(stated.Kind, deref(a.TokenContext), project) != tokenContext(stated.Kind, stated.Context, project), newItem
}

func itemAway(ref string, err error) error {
	return &lifecycle.Refusal{Status: http.StatusServiceUnavailable, Message: "The work item " + cut(ref, 100) + " could not be looked up; try again shortly: " + cut(err.Error(), 300)}
}

// WantProjectAgents makes projectID's project agents those of want, and
// answers them. An agent is removed alone: the workspace and the others in it
// stay. The workspace of a project that wants none any more is stopped.
//
// An entry that cannot be applied is skipped, and the others are applied (qits-5404): the agent of its
// name is neither changed nor removed. What is wrong with the statement itself refuses all of it.
func (s *Service) WantProjectAgents(ctx context.Context, projectID string, want ProjectAgents) ([]ProjectAgentView, error) {
	if err := want.check(); err != nil {
		return nil, err
	}
	repo, found, err := s.Repositories.Find(ctx, want.RepositoryID)
	if err != nil {
		return nil, err
	}
	of := ""
	if found {
		if of, err = s.projectSlug(ctx, projectID); err != nil {
			return nil, err
		}
	}
	if of == "" || repo.ProjectSlug != of {
		return nil, badRequest("The repository " + want.RepositoryID + " is not one of the project's")
	}
	want.repository = repo.Ref()
	if id := store.RepositoryID(want.RepositoryID); id != "" {
		want.repository.RepositoryID = id // as it was sent
	}
	want.ProjectSlug = workids.Slug(want.ProjectSlug)
	if want.ProjectSlug != of { // the agents are found by the slug: these would be another project's
		return nil, badRequest("The project's slug is " + of + ", not " + cut(want.ProjectSlug, 100))
	}
	project := projectRef{slug: of, id: strings.ToLower(projectID)}
	rows, err := s.q.ListActiveProjectAgents(ctx, of)
	if err != nil {
		return nil, err
	}
	usable, err := s.usable(ctx, project, rows, want)
	if err != nil {
		return nil, err
	}
	s.projectLock.Lock()
	defer s.projectLock.Unlock()
	if rows, err = s.q.ListActiveProjectAgents(ctx, of); err != nil {
		return nil, err
	}
	known := map[string]store.AgentWorktree{}
	for _, a := range rows {
		known[deref(a.AgentName)] = a
	}
	wantedNames := map[string]bool{}
	for _, w := range want.Agents {
		wantedNames[w.Name] = true
	}
	applied := 0
	var failed error // of a write that failed for no reason of its entry
	for _, w := range usable {
		if a, ok := known[w.Name]; ok {
			err = s.updateProjectAgent(ctx, project, a, want, w)
		} else if oldName, ok := renamedProjectAgent(w.Name); ok && !wantedNames[oldName] {
			if a, exists := known[oldName]; exists {
				err = s.updateProjectAgent(ctx, project, a, want, w)
				if err == nil {
					s.log().Info("a project agent was renamed in place", "agent", a.ID, "project", want.ProjectSlug, "from", oldName, "to", w.Name)
				}
				delete(known, oldName)
			} else {
				err = s.insertProjectAgent(ctx, want, w)
			}
		} else {
			err = s.insertProjectAgent(ctx, want, w)
		}
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err == nil:
			applied++
			continue
		case !entrysFault(err):
			failed = err
		}
		s.skipped(want, w, err)
	}
	if applied == 0 && failed != nil {
		return nil, failed // not the entries but the database: the statement did nothing
	}
	for _, w := range want.Agents {
		delete(known, w.Name) // named, also by an entry that was skipped
		if oldName, ok := renamedProjectAgent(w.Name); ok && !wantedNames[oldName] {
			delete(known, oldName)
		}
	}
	for _, a := range known {
		s.removeProjectAgent(ctx, a)
	}
	if len(want.Agents) == 0 {
		s.stopProjectSlot(ctx, want.repository)
	}
	// Read before the scheduler is woken, so the answer is what the statement made of them.
	out, err := s.ProjectAgentsOf(ctx, projectID)
	s.Kick()
	return out, err
}

// entrysFault tells whether a write failed for what the entry says: it was refused, or the database took
// its values for wrong (SQLSTATE classes 22 and 23).
func entrysFault(err error) bool {
	if _, refused := lifecycle.AsRefusal(err); refused {
		return true
	}
	var pg *pgconn.PgError
	return asPg(err, &pg) && (strings.HasPrefix(pg.Code, "22") || strings.HasPrefix(pg.Code, "23"))
}

// ProjectAgentsOf are the project agents of the project named by either id.
func (s *Service) ProjectAgentsOf(ctx context.Context, projectID string) ([]ProjectAgentView, error) {
	project, err := s.projectNamed(ctx, projectRefOf(projectID, ""))
	if err != nil {
		return nil, err
	}
	rows, err := s.q.ListActiveProjectAgents(ctx, project.slug)
	if err != nil {
		return nil, err
	}
	out := make([]ProjectAgentView, 0, len(rows))
	for _, a := range rows {
		if s.isChangingSession(a.ID) {
			a.CommandID = nil // its harness is stopped now
		}
		var activity *string
		if st, ok := s.activity.reportedOf(a); ok {
			activity = &st
		}
		out = append(out, ProjectAgentView{AgentID: a.ID.String(), Name: deref(a.AgentName), Surface: deref(a.Surface),
			RunState: enum.Of(apigen.ParseAgentRunState, a.RunState), Harness: harnessOrDefault(a.Harness), Model: a.Model, Effort: a.Effort, SessionID: a.SessionID, CommandID: a.CommandID, TokenSubject: a.CommissionedTokenSubject,
			WorkspaceRowID: a.WorkspaceID, Activity: enum.Ptr(apigen.ParseAgentActivityState, activity), WaitingSince: a.WaitingSince,
			MessageUnheard: a.PendingText != nil, StartRefusal: a.StartRefusal, EndSessionWaitsFor: s.endSessionWaitsFor(ctx, a)})
	}
	return out, nil
}

func (s *Service) insertProjectAgent(ctx context.Context, want ProjectAgents, w ProjectAgent) error {
	now := s.now()
	repoProject, repoName := want.repository.Names()
	in := store.InsertProjectAgentParams{ID: uuid.Must(uuid.NewV7()), RepositoryID: want.repository.RepositoryID,
		RepositoryProject: repoProject, RepositoryName: repoName, ProjectSlug: &want.ProjectSlug, AgentName: &w.Name, Surface: &w.Surface,
		TokenKind: &w.Token.Kind, TokenContext: &w.Token.Context, TokenEntity: trimmed(&w.Token.Entity),
		TokenEntityQualifiedID: trimmed(&w.Token.entityQualifiedID),
		Description:            trimmed(&w.Description), SessionID: trimmed(&w.SessionID), Harness: cmp.Or(w.Harness, apigen.AgentHarnessClaude.String()), NextHarness: trimmed(&w.Harness),
		NextModel: trimmed(&w.Model), NextEffort: trimmed(&w.Effort),
		RunState: startState(w.State), CreatedAt: now, QueuedAt: &now}
	if in.SessionID != nil {
		ended, err := s.q.IsSessionEnded(ctx, *in.SessionID)
		if err != nil {
			return err
		}
		if ended || w.EndSession.ends(*in.SessionID) {
			in.SessionID, in.EndedSessionID = nil, in.SessionID
		} else if in.Harness, err = s.q.FindSessionHarness(ctx, *in.SessionID); isNoRows(err) {
			in.Harness = apigen.AgentHarnessClaude.String() // every session was one before qits-5859
		} else if err != nil {
			return err
		}
	}
	if in.SessionID == nil {
		in.Model, in.Effort = trimmed(&w.Model), trimmed(&w.Effort)
	}
	if w.EndSession != nil && in.SessionID == nil {
		in.EndedSessionAskedAt = ptr(w.EndSession.askedAt()) // it begins anew by itself
	}
	_, err := s.q.InsertProjectAgent(ctx, in)
	if uniqueViolation(err) {
		return conflict(CodeNameTaken, "Another agent of the project is named "+w.Name)
	}
	if err != nil {
		return err
	}
	s.log().Info("a project agent was created", "agent", in.ID, "project", want.ProjectSlug, "name", w.Name, "state", in.RunState)
	return nil
}

// startState: a wanted agent waits for its workspace first.
func startState(wanted string) string {
	if wanted == apigen.AgentRunStateStopped.String() {
		return apigen.AgentRunStateStopped.String()
	}
	return apigen.AgentRunStateQueued.String()
}

func (s *Service) updateProjectAgent(ctx context.Context, project projectRef, a store.AgentWorktree, want ProjectAgents, w ProjectAgent) error {
	newToken, newItem := tokenChange(a, w.Token, project)
	if newToken || !a.Repository().Is(want.repository) || deref(a.ProjectSlug) != want.ProjectSlug || deref(a.AgentName) != w.Name || deref(a.Surface) != w.Surface ||
		deref(a.Description) != strings.TrimSpace(w.Description) || (a.TokenEntityQualifiedID == nil && w.Token.entityQualifiedID != "") {
		repoProject, repoName := want.repository.Names()
		if _, err := s.q.UpdateProjectAgent(ctx, store.UpdateProjectAgentParams{ID: a.ID, RepositoryID: want.repository.RepositoryID,
			RepositoryProject: repoProject, RepositoryName: repoName, ProjectSlug: &want.ProjectSlug, AgentName: &w.Name, Surface: &w.Surface, Description: trimmed(&w.Description), TokenKind: &w.Token.Kind,
			TokenContext: &w.Token.Context, TokenEntity: trimmed(&w.Token.Entity),
			TokenEntityQualifiedID: trimmed(&w.Token.entityQualifiedID), NewItem: newItem, DropToken: newToken}); err != nil {
			return err
		}
	}
	ask := store.AskEndSessionParams{ID: a.ID, NextHarness: trimmed(&w.Harness), NextModel: trimmed(&w.Model), NextEffort: trimmed(&w.Effort), SessionID: nil, AskedAt: nil, Force: false}
	if w.EndSession != nil {
		ask.SessionID, ask.AskedAt, ask.Force = trimmed(&w.EndSession.SessionID), ptr(w.EndSession.askedAt()), w.EndSession.Force
	}
	_, err := s.q.AskEndSession(ctx, ask)
	if err != nil {
		return err
	}
	switch {
	case w.State == apigen.AgentRunStateStopped.String() && a.RunState != apigen.AgentRunStateStopped.String():
		_, err = s.stopWhen(ctx, a.ID, projectWantedBy, nil)
	case w.State == apigen.AgentRunStateRunning.String() && a.RunState == apigen.AgentRunStateStopped.String():
		_, err = s.Restart(ctx, a.ID, projectWantedBy)
	case newToken && a.RunState == apigen.AgentRunStateRunning.String() && s.isStarted(a.ID):
		// Its harness holds the old token in its environment.
		if again := s.restartRunning(ctx, a, projectWantedBy); again != nil {
			s.log().Warn("a project agent's token changed, but its harness could not be stopped; the old token is revoked, "+
				"and the agent needs a restart", "agent", a.ID, "name", w.Name, "error", again)
		}
	}
	if old := deref(a.CommissionedTokenID); newToken && old != "" && s.Tokens != nil {
		s.Tokens.Delete(context.WithoutCancel(ctx), old)
	}
	return err
}

func (s *Service) removeProjectAgent(ctx context.Context, a store.AgentWorktree) {
	stopped := false
	if a.WorkspaceID != nil && a.RunState == apigen.AgentRunStateRunning.String() {
		stopped = s.removeOn(ctx, *a.WorkspaceID, a.ID, true, nil) == outcomeOK
	}
	s.markRemoved(ctx, a.ID, RemovedNotWanted, stopped, "its project does not want it any more", projectWantedBy)
}

// stopProjectSlot gives the project workspace's lease back. The row stays,
// and its volume with it, for the next agent the project wants.
func (s *Service) stopProjectSlot(ctx context.Context, repository store.Repository) {
	w, err := s.q.FindProjectSlot(ctx, store.FindProjectSlotParams(repository))
	if err != nil || (w.LeaseID == nil && !placedOnNodes(&w)) {
		if err != nil && !isNoRows(err) {
			s.warn("stop the project workspace", err)
		}
		return
	}
	if err := s.Lifecycle.Stop(ctx, w.ID, projectWantedBy); err != nil {
		s.log().Warn("could not stop a project workspace nobody uses", "workspace", w.ID, "error", err)
	}
}
