package store

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Repository is how a row or a caller names a repository: by its UUID, and by its project's slug and its
// name (qits-4935). Each may be "". The UUID decides where both sides have one, since a repository can
// be renamed; the names decide for a row or a caller without it. The queries on repositories say the same.
type Repository struct{ RepositoryID, RepositoryProject, RepositoryName string }

// Key names the repository in one text, for a lookup (lifecycle.RepositoryClient.Find) or a cache: its
// UUID, else <project>/<name>; "" when it has neither.
func (r Repository) Key() string {
	if r.RepositoryID != "" || r.RepositoryProject == "" || r.RepositoryName == "" {
		return r.RepositoryID
	}
	return r.RepositoryProject + "/" + r.RepositoryName
}

// RepositoryID is the UUID in a Key, "" when the key is <project>/<name>.
func RepositoryID(key string) string {
	if strings.Contains(key, "/") {
		return ""
	}
	return key
}

// Is tells whether both name one repository.
func (r Repository) Is(o Repository) bool {
	if r.RepositoryID != "" && o.RepositoryID != "" {
		return r.RepositoryID == o.RepositoryID
	}
	return r.RepositoryName != "" && r.RepositoryProject != "" &&
		r.RepositoryProject == o.RepositoryProject && r.RepositoryName == o.RepositoryName
}

// Names are the project and the name as a row stores them: both, or neither.
func (r Repository) Names() (project, name *string) {
	if r.RepositoryProject == "" || r.RepositoryName == "" {
		return nil, nil
	}
	return &r.RepositoryProject, &r.RepositoryName
}

func text(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func repositoryOf(id, project, name *string) Repository {
	return Repository{text(id), text(project), text(name)}
}

// Repository is the workspace's.
func (w Workspace) Repository() Repository {
	return repositoryOf(w.RepositoryID, w.RepositoryProject, w.RepositoryName)
}

// Repository is the one the agent works in.
func (a AgentWorktree) Repository() Repository {
	return repositoryOf(a.RepositoryID, a.RepositoryProject, a.RepositoryName)
}

// Repository is the one the branch was pushed to.
func (b AgentBranch) Repository() Repository {
	return repositoryOf(b.RepositoryID, b.RepositoryProject, b.RepositoryName)
}

// Item names the agent's own work item to a service that takes either id: the UUID, else the qualified
// id; "" for an agent that holds none.
func (a AgentWorktree) Item() string {
	if id := text(a.WorkID); id != "" {
		return id
	}
	return text(a.WorkQualifiedID)
}

// ItemQualifiedID is the qualified id of the agent's work item for an answer: as its dispatch stored it, else
// as the background pass filled it later; nil without either.
func (a AgentWorktree) ItemQualifiedID() *string {
	if strings.TrimSpace(text(a.EntityID)) != "" || a.WorkQualifiedID == nil {
		return a.EntityID
	}
	return a.WorkQualifiedID
}

// Project names the project of a named or a project agent to a service that takes either id.
func (a AgentWorktree) Project() string {
	if id := text(a.ProjectID); id != "" {
		return id
	}
	return text(a.ProjectSlug)
}

// IsDesk tells whether a desk holds the wait: neither an agent nor a project agent does.
func (w AgentWait) IsDesk() bool {
	return w.DeskProjectID != nil || (w.AgentID == nil && w.ProjectAgentSubject == nil && w.ProjectSlug != nil)
}

// HolderProject names the project of the desk or the project agent that holds the wait: its UUID, else
// its slug.
func (w AgentWait) HolderProject() string {
	switch {
	case w.DeskProjectID != nil:
		return w.DeskProjectID.String()
	case w.ProjectAgentProjectID != nil:
		return w.ProjectAgentProjectID.String()
	}
	return text(w.ProjectSlug)
}

// Item names the work item the wait is held for: its UUID, else its qualified id; "" without one.
func (w AgentWait) Item() string {
	if w.WorkID != nil {
		return w.WorkID.String()
	}
	return text(w.WorkQualifiedID)
}

// UpsertAgentBranchParams are a push.
type UpsertAgentBranchParams struct {
	AgentID           uuid.UUID
	RepositoryID      string
	RepositoryProject string
	RepositoryName    string
	Branch            string
	Sha               *string
	PushedAt          time.Time
}

// UpsertAgentBranch records a push: a later one of the same branch moves the row's sha and time. No unique
// index covers a repository named by its UUID in one row and by its name in the other, so the row is
// looked for first.
func (q *Queries) UpsertAgentBranch(ctx context.Context, p UpsertAgentBranchParams) error {
	project, name := Repository{p.RepositoryID, p.RepositoryProject, p.RepositoryName}.Names()
	moved := UpdateAgentBranchParams{AgentID: p.AgentID, Branch: p.Branch, Sha: p.Sha, PushedAt: p.PushedAt,
		RepositoryID: p.RepositoryID, RepositoryProject: p.RepositoryProject, RepositoryName: p.RepositoryName,
		NewProject: project, NewName: name}
	n, err := q.UpdateAgentBranch(ctx, moved)
	if err != nil || n > 0 {
		return err
	}
	n, err = q.InsertAgentBranch(ctx, InsertAgentBranchParams{AgentID: p.AgentID, Branch: p.Branch, Sha: p.Sha, PushedAt: p.PushedAt,
		RepositoryID: p.RepositoryID, RepositoryProject: project, RepositoryName: name})
	if err == nil && n == 0 { // another writer was first
		_, err = q.UpdateAgentBranch(ctx, moved)
	}
	return err
}
