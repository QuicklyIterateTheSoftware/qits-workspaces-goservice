package agents

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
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
	// keeps its own.
	SessionID string
}

// ProjectAgentToken is what the agent's token is minted with; never a token.
// Context is the project's id, but a refinement session's room; Entity is the
// work item of a refinement session. Both take the readable id too, and are
// kept and minted as UUIDs (technicalTokens, tokenChange).
type ProjectAgentToken struct {
	Kind    string
	Context string
	Entity  string
	// entityQualifiedID is Entity's qualified id when the statement named the item by it.
	entityQualifiedID string
}

// kindRefinement is the token kind of a refinement session.
const kindRefinement = "refinement"

// ProjectAgentView is a project agent as its project reads it back.
type ProjectAgentView = apigen.ProjectAgentView

var projectAgentName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

func (w ProjectAgents) check() error {
	if strings.TrimSpace(w.ProjectSlug) == "" || strings.TrimSpace(w.RepositoryID) == "" {
		return badRequest("projectSlug and repositoryId are required")
	}
	seen := map[string]bool{}
	for _, a := range w.Agents {
		switch {
		case !projectAgentName.MatchString(a.Name):
			return badRequest("An agent's name is a lower case letter, then up to 63 of a-z, 0-9 and -")
		case seen[a.Name]:
			return badRequest("The agent " + a.Name + " is named twice")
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
		}
		seen[a.Name] = true
	}
	return nil
}

// technicalTokens puts the UUIDs into the tokens of want, by which rows without a readable id are found, as
// far as they are known. The project may name itself by its slug and an item by qits-123: an item that a
// known agent holds is as it is there, any other is looked up. An item that is of another project, that is not there or that
// cannot be looked up refuses the whole statement, before anything of it is done.
func (s *Service) technicalTokens(ctx context.Context, project projectRef, known []store.AgentWorktree, want *ProjectAgents) error {
	want.Agents = slices.Clone(want.Agents)
	for i := range want.Agents {
		a := &want.Agents[i]
		if a.Token.Kind != kindRefinement {
			a.Token.Context = tokenContext(a.Token.Kind, a.Token.Context, project)
			continue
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
			continue
		}
		if q := workids.Qualified(ref); q != "" {
			if k := slices.IndexFunc(known, func(row store.AgentWorktree) bool {
				return deref(row.TokenEntityQualifiedID) == q && (row.TokenEntity == nil || uuidShaped.MatchString(*row.TokenEntity))
			}); k >= 0 {
				a.Token.Entity, a.Token.entityQualifiedID = strings.ToLower(deref(known[k].TokenEntity)), q
				continue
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
		case !(projectRef{slug: workids.Slug(want.repository.RepositoryProject), id: project.id}).has(item.ProjectID, workids.Slug(item.ProjectSlug)):
			return badRequest("The agent " + a.Name + " names a work item of another project: " + cut(ref, 100))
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
	projectID, want.ProjectSlug = strings.ToLower(projectID), strings.ToLower(strings.TrimSpace(want.ProjectSlug))
	project := projectRef{slug: want.ProjectSlug, id: projectID}
	rows, err := s.projectAgents(ctx, project)
	if err != nil {
		return nil, err
	}
	if err := s.slugIsOf(ctx, project, rows); err != nil {
		return nil, err
	}
	if err := s.technicalTokens(ctx, project, rows, &want); err != nil {
		return nil, err
	}
	s.projectLock.Lock()
	defer s.projectLock.Unlock()
	if rows, err = s.projectAgents(ctx, project); err != nil {
		return nil, err
	}
	known := map[string]store.AgentWorktree{}
	for _, a := range rows {
		known[deref(a.AgentName)] = a
	}
	for _, w := range want.Agents {
		if a, ok := known[w.Name]; ok {
			delete(known, w.Name)
			err = s.updateProjectAgent(ctx, project, a, want, w)
		} else {
			err = s.insertProjectAgent(ctx, projectID, want, w)
		}
		if err != nil {
			return nil, err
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

func (s *Service) projectAgents(ctx context.Context, p projectRef) ([]store.AgentWorktree, error) {
	return s.q.ListActiveProjectAgents(ctx, store.ListActiveProjectAgentsParams{ProjectSlug: p.slug, ProjectID: p.id})
}

// slugIsOf refuses a statement whose slug this service knows as another project's, or whose project it
// knows by another slug: the agents are found by the slug, so it would remove the other project's.
func (s *Service) slugIsOf(ctx context.Context, project projectRef, rows []store.AgentWorktree) error {
	for _, a := range rows {
		if a.ProjectID != nil && !strings.EqualFold(*a.ProjectID, project.id) {
			return badRequest("The slug " + cut(project.slug, 100) + " is another project's")
		}
	}
	held, err := s.q.FindProjectSlug(ctx, project.id)
	if err != nil && !isNoRows(err) {
		return err
	}
	if held != "" && held != project.slug {
		return badRequest("The project's slug is " + held + ", not " + cut(project.slug, 100))
	}
	return nil
}

// ProjectAgentsOf are the project agents of the project named by either id.
func (s *Service) ProjectAgentsOf(ctx context.Context, projectID string) ([]ProjectAgentView, error) {
	project, err := s.project(ctx, projectID, "")
	if err != nil {
		return nil, err
	}
	rows, err := s.projectAgents(ctx, project)
	if err != nil {
		return nil, err
	}
	out := make([]ProjectAgentView, 0, len(rows))
	for _, a := range rows {
		var activity *string
		if st, ok := s.activity.reportedOf(a); ok {
			activity = &st
		}
		out = append(out, ProjectAgentView{AgentID: a.ID.String(), Name: deref(a.AgentName), Surface: deref(a.Surface),
			RunState: enum.Of(apigen.ParseAgentRunState, a.RunState), SessionID: a.SessionID, CommandID: a.CommandID, TokenSubject: a.CommissionedTokenSubject,
			WorkspaceRowID: a.WorkspaceID, Activity: enum.Ptr(apigen.ParseAgentActivityState, activity), WaitingSince: a.WaitingSince,
			MessageUnheard: a.PendingText != nil, StartRefusal: a.StartRefusal})
	}
	return out, nil
}

func (s *Service) insertProjectAgent(ctx context.Context, projectID string, want ProjectAgents, w ProjectAgent) error {
	now := s.now()
	repoProject, repoName := want.repository.Names()
	a, err := s.q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{ID: uuid.Must(uuid.NewV7()), RepositoryID: want.repository.RepositoryID,
		RepositoryProject: repoProject, RepositoryName: repoName, ProjectID: &projectID, ProjectSlug: &want.ProjectSlug, AgentName: &w.Name, Surface: &w.Surface,
		TokenKind: &w.Token.Kind, TokenContext: &w.Token.Context, TokenEntity: trimmed(&w.Token.Entity),
		TokenEntityQualifiedID: trimmed(&w.Token.entityQualifiedID),
		Description:            trimmed(&w.Description), SessionID: trimmed(&w.SessionID), Harness: apigen.AgentHarnessClaude.String(),
		RunState: startState(w.State), CreatedAt: now, QueuedAt: &now})
	if uniqueViolation(err) {
		return conflict(CodeNameTaken, "Another agent of the project is named "+w.Name)
	}
	if err != nil {
		return err
	}
	s.log().Info("a project agent was created", "agent", a.ID, "project", want.ProjectSlug, "name", w.Name, "state", a.RunState)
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
	if newToken || !a.Repository().Is(want.repository) || deref(a.ProjectSlug) != want.ProjectSlug || deref(a.Surface) != w.Surface ||
		deref(a.Description) != strings.TrimSpace(w.Description) || (a.TokenEntityQualifiedID == nil && w.Token.entityQualifiedID != "") {
		repoProject, repoName := want.repository.Names()
		if _, err := s.q.UpdateProjectAgent(ctx, store.UpdateProjectAgentParams{ID: a.ID, RepositoryID: want.repository.RepositoryID,
			RepositoryProject: repoProject, RepositoryName: repoName, ProjectSlug: &want.ProjectSlug, Surface: &w.Surface, Description: trimmed(&w.Description), TokenKind: &w.Token.Kind,
			TokenContext: &w.Token.Context, TokenEntity: trimmed(&w.Token.Entity),
			TokenEntityQualifiedID: trimmed(&w.Token.entityQualifiedID), NewItem: newItem, DropToken: newToken}); err != nil {
			return err
		}
	}
	var err error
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
		stopped = s.removeOn(ctx, *a.WorkspaceID, a.ID, true) == outcomeOK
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
