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
	// RepositoryID is the project's wrapper, whose checkout they read.
	RepositoryID string
	Agents       []ProjectAgent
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
// kept, compared and minted as UUIDs (technicalTokens).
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
		case a.State != store.RunRunning && a.State != store.RunStopped:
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

// technicalTokens puts the UUIDs into the tokens of want. A token of another
// context or entity is a new one, for which the old is revoked and the agent
// started again: that the project says the same thing by its slug or by qits-123
// must not look so (qits-4935). An item that is of another project, that is not
// there or that cannot be looked up refuses the whole statement, before
// anything of it is done.
func (s *Service) technicalTokens(ctx context.Context, projectID string, want *ProjectAgents) error {
	projectID, want.Agents = strings.ToLower(projectID), slices.Clone(want.Agents)
	for i := range want.Agents {
		a := &want.Agents[i]
		if a.Token.Kind != kindRefinement {
			if context := strings.TrimSpace(a.Token.Context); strings.EqualFold(context, want.ProjectSlug) || strings.EqualFold(context, projectID) {
				a.Token.Context = projectID
			}
			continue
		}
		ref := strings.TrimSpace(a.Token.Entity)
		if uuidShaped.MatchString(ref) {
			a.Token.Entity = strings.ToLower(ref)
			continue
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
		case !strings.EqualFold(item.ProjectID, projectID):
			return badRequest("The agent " + a.Name + " names a work item of another project: " + cut(ref, 100))
		}
		a.Token.Entity, a.Token.entityQualifiedID = strings.ToLower(item.ID), item.QualifiedID
	}
	return nil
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
	owner, found, err := s.ProjectOfRepository(ctx, want.RepositoryID)
	if err != nil {
		return nil, err
	}
	if !found || !strings.EqualFold(owner, projectID) {
		return nil, badRequest("The repository " + want.RepositoryID + " is not one of the project's")
	}
	if err := s.technicalTokens(ctx, projectID, &want); err != nil {
		return nil, err
	}
	s.projectLock.Lock()
	defer s.projectLock.Unlock()
	rows, err := s.q.ListActiveProjectAgents(ctx, projectID)
	if err != nil {
		return nil, err
	}
	known := map[string]store.AgentWorktree{}
	for _, a := range rows {
		known[deref(a.AgentName)] = a
	}
	for _, w := range want.Agents {
		if a, ok := known[w.Name]; ok {
			delete(known, w.Name)
			err = s.updateProjectAgent(ctx, a, want, w)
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
		s.stopProjectSlot(ctx, want.RepositoryID)
	}
	// Read before the scheduler is woken, so the answer is what the statement made of them.
	out, err := s.ProjectAgentsOf(ctx, projectID)
	s.Kick()
	return out, err
}

// ProjectAgentsOf are the project agents of projectID.
func (s *Service) ProjectAgentsOf(ctx context.Context, projectID string) ([]ProjectAgentView, error) {
	rows, err := s.q.ListActiveProjectAgents(ctx, projectID)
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
	a, err := s.q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{ID: uuid.Must(uuid.NewV7()), RepositoryID: want.RepositoryID,
		ProjectID: &projectID, ProjectSlug: &want.ProjectSlug, AgentName: &w.Name, Surface: &w.Surface,
		TokenKind: &w.Token.Kind, TokenContext: &w.Token.Context, TokenEntity: trimmed(&w.Token.Entity),
		TokenEntityQualifiedID: trimmed(&w.Token.entityQualifiedID),
		Description:            trimmed(&w.Description), SessionID: trimmed(&w.SessionID), Harness: store.HarnessClaude,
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
	if wanted == store.RunStopped {
		return store.RunStopped
	}
	return store.RunQueued
}

func (s *Service) updateProjectAgent(ctx context.Context, a store.AgentWorktree, want ProjectAgents, w ProjectAgent) error {
	newToken := deref(a.TokenKind) != w.Token.Kind || deref(a.TokenContext) != w.Token.Context || deref(a.TokenEntity) != w.Token.Entity
	if newToken || a.RepositoryID != want.RepositoryID || deref(a.ProjectSlug) != want.ProjectSlug || deref(a.Surface) != w.Surface ||
		deref(a.Description) != strings.TrimSpace(w.Description) {
		if _, err := s.q.UpdateProjectAgent(ctx, store.UpdateProjectAgentParams{ID: a.ID, RepositoryID: want.RepositoryID,
			ProjectSlug: &want.ProjectSlug, Surface: &w.Surface, Description: trimmed(&w.Description), TokenKind: &w.Token.Kind,
			TokenContext: &w.Token.Context, TokenEntity: trimmed(&w.Token.Entity),
			TokenEntityQualifiedID: trimmed(&w.Token.entityQualifiedID), DropToken: newToken}); err != nil {
			return err
		}
	}
	var err error
	switch {
	case w.State == store.RunStopped && a.RunState != store.RunStopped:
		_, err = s.stopWhen(ctx, a.ID, projectWantedBy, nil)
	case w.State == store.RunRunning && a.RunState == store.RunStopped:
		_, err = s.Restart(ctx, a.ID, projectWantedBy)
	case newToken && a.RunState == store.RunRunning && s.isStarted(a.ID):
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
	if a.WorkspaceID != nil && a.RunState == store.RunRunning {
		stopped = s.removeOn(ctx, *a.WorkspaceID, a.ID, true) == outcomeOK
	}
	s.markRemoved(ctx, a.ID, RemovedNotWanted, stopped, "its project does not want it any more", projectWantedBy)
}

// stopProjectSlot gives the project workspace's lease back. The row stays,
// and its volume with it, for the next agent the project wants.
func (s *Service) stopProjectSlot(ctx context.Context, repositoryID string) {
	w, err := s.q.FindProjectSlot(ctx, repositoryID)
	if err != nil || w.LeaseID == nil {
		if err != nil && !isNoRows(err) {
			s.warn("stop the project workspace", err)
		}
		return
	}
	if err := s.Lifecycle.Stop(ctx, w.ID, projectWantedBy); err != nil {
		s.log().Warn("could not stop a project workspace nobody uses", "workspace", w.ID, "error", err)
	}
}
