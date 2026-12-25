// Package refs turns the readable ids of a request into the technical ones the handlers use: a
// work item's qualified id (qits-123), a project's slug or name, a repository's name, and for an
// agent the work item it works on. There is one resolver per kind. Wrap applies them to the path,
// query and body fields of a route, before the handler, so that every check of the handler is made
// on the resolved object. A technical id passes as it is, and costs no call to another service. A route
// that only looks for the agents of an item gets its qualified id: they are found by it (workids).
// What a partner compares by is its own business: the answers give both ids (qits-4935).
package refs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Projects is what the resolver asks the owning services. *agents.ProjectsClient is one.
type Projects interface {
	WorkItem(ctx context.Context, ref string) (agents.WorkItem, bool, error)
	ListProjects(ctx context.Context) ([]agents.ProjectDecl, error)
	ProjectSlug(ctx context.Context, id string) (string, error)
	ProjectID(ctx context.Context, slug string) (id string, found bool, err error)
	Repositories(ctx context.Context, project string) ([]lifecycle.Repository, error)
}

// Resolver resolves ids.
type Resolver struct {
	Queries  *store.Queries
	Projects Projects
	Log      *slog.Logger

	// workIDs finds the other id of an item whose agent's row has only that one.
	workIDs workids.IDs

	mu       sync.Mutex
	projects []agents.ProjectDecl
	readAt   time.Time
}

// New is a Resolver that asks projects; nil resolves nothing, and every id passes as it is.
func New(q *store.Queries, projects Projects, log *slog.Logger) *Resolver {
	r := &Resolver{Queries: q, Projects: projects, Log: log}
	if projects != nil {
		r.workIDs.Lookup = agents.LookUp(projects)
		r.workIDs.Missing, r.workIDs.Unnamed, r.workIDs.Unlinked = q.AreReadableIDsMissing, q.ListItemsNamedByUUIDAlone, q.AreUUIDsMissing
	}
	return r
}

// projectsKept is how long the project list is kept. A project it does not hold is asked for again.
const projectsKept = time.Minute

func isUUID(ref string) bool {
	_, err := uuid.Parse(ref)
	return err == nil && len(ref) == 36
}

func refuse(status int, format string, args ...any) error {
	return &lifecycle.Refusal{Status: status, Message: fmt.Sprintf(format, args...)}
}

// short bounds a caller's text in a message.
func short(ref string) string {
	if r := []rune(ref); len(r) > 100 {
		return string(r[:100])
	}
	return ref
}

func (r *Resolver) unreachable(service, what, ref string, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	r.Log.Warn("an id could not be looked up", "kind", what, "ref", short(ref), "error", err)
	return refuse(http.StatusServiceUnavailable, "%s could not be asked for %s %s; try again shortly.", service, what, short(ref))
}

// Agent is the id of the agent ref names: an agent's own id, or a work item, by its qualified id or
// its id, for the one ACTIVE agent that works on it. The agent is selected by the qualified id that
// qits-projects answered for its item, never by the one its dispatch gave; qits-projects is asked only
// when no agent has it. A UUID that names neither passes as it is: the handler answers it as an unknown
// agent.
func (r *Resolver) Agent(ctx context.Context, ref string) (string, error) {
	if isUUID(ref) {
		if _, err := r.Queries.GetAgent(ctx, uuid.MustParse(ref)); !errors.Is(err, pgx.ErrNoRows) {
			return ref, nil // an agent; or the handler meets the same error
		}
	}
	work := workids.RefOf(ref, "")
	found, err := r.Queries.FindActiveAgentByWork(ctx, store.FindActiveAgentByWorkParams(work))
	if errors.Is(err, pgx.ErrNoRows) {
		if r.Projects == nil {
			return ref, nil // the handler answers it as an unknown agent
		}
		// The item may not be there, or its agent's row may have only the other id.
		if !isUUID(ref) {
			item, again := r.asked(ctx, ref)
			if again != nil {
				return "", again
			}
			work = workids.RefOf(item.ID, item.QualifiedID)
		}
		both, again := r.workIDs.Refs(ctx, []workids.Ref{work})
		if again != nil {
			return "", r.unreachable("qits-projects", "work item", ref, again)
		}
		if both[0] != workids.RefOf(ref, "") {
			found, err = r.Queries.FindActiveAgentByWork(ctx, store.FindActiveAgentByWorkParams(both[0]))
		}
	}
	switch {
	case err == nil:
		return found.ID.String(), nil
	case !errors.Is(err, pgx.ErrNoRows):
		return "", err
	case isUUID(ref):
		return ref, nil
	}
	return "", refuse(http.StatusNotFound, "No active agent works on %s.", short(ref))
}

// Work is the id of a work item, by its qualified id: that one itself when qits-projects does not say the
// UUID, for the handlers take either.
func (r *Resolver) Work(ctx context.Context, ref string) (string, error) {
	item, err := r.item(ctx, ref)
	return cmp.Or(item.ID, item.QualifiedID), err
}

// Named is the work item ref names by either id, for a route that only looks for its agents: a qualified
// id as qits-projects writes it. It must be there.
func (r *Resolver) Named(ctx context.Context, ref string) (string, error) {
	item, err := r.item(ctx, ref)
	if q := workids.Qualified(ref); err == nil && q != "" {
		return q, nil
	}
	return item.ID, err
}

// item is the work item ref names; of a technical id it holds only the id.
func (r *Resolver) item(ctx context.Context, ref string) (agents.WorkItem, error) {
	if isUUID(ref) {
		return agents.WorkItem{ID: strings.ToLower(ref)}, nil
	}
	if r.Projects == nil {
		return agents.WorkItem{ID: ref}, nil
	}
	// An agent's row has both ids of its item, as qits-projects said them, and they never change.
	if q := workids.Qualified(ref); q != "" {
		id, err := r.Queries.FindWorkIDByQualifiedID(ctx, q)
		if err == nil {
			return agents.WorkItem{ID: id, QualifiedID: q}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return agents.WorkItem{}, err
		}
	}
	return r.asked(ctx, ref)
}

// asked is the work item as qits-projects answers it now.
func (r *Resolver) asked(ctx context.Context, ref string) (agents.WorkItem, error) {
	item, found, err := r.Projects.WorkItem(ctx, ref)
	if err != nil {
		return item, r.unreachable("qits-projects", "work item", ref, err)
	}
	if !found {
		return item, refuse(http.StatusNotFound, "Work item not found: %s", short(ref))
	}
	return item, nil
}

// Project is the id of a project, by its slug, else its name, in any case: the handlers compare it with
// the project a token names and with stored rows, which hold the UUID.
func (r *Resolver) Project(ctx context.Context, ref string) (string, error) {
	if isUUID(ref) || r.Projects == nil {
		return ref, nil
	}
	slug, err := r.slug(ctx, ref)
	if err != nil {
		return "", err
	}
	id, found, err := r.Projects.ProjectID(ctx, slug)
	if err != nil {
		return "", r.unreachable("qits-projects", "project", ref, err)
	}
	if !found {
		return "", refuse(http.StatusNotFound, "Project not found: %s", short(ref))
	}
	return id, nil
}

// slug is the slug of the project ref names by its slug, else its name, in any case.
func (r *Resolver) slug(ctx context.Context, ref string) (string, error) {
	matching := func(all []agents.ProjectDecl, name func(agents.ProjectDecl) string) []agents.ProjectDecl {
		return slices.DeleteFunc(slices.Clone(all), func(p agents.ProjectDecl) bool { return !strings.EqualFold(name(p), ref) })
	}
	for _, fresh := range []bool{false, true} {
		all, err := r.list(ctx, fresh)
		if err != nil {
			return "", r.unreachable("qits-projects", "project", ref, err)
		}
		found := matching(all, func(p agents.ProjectDecl) string { return p.Slug })
		// A name counts only in a list read now: in the kept one, the project with this slug may be
		// missing for being new, and another may have the slug for its name.
		if len(found) == 0 && fresh {
			found = matching(all, func(p agents.ProjectDecl) string { return p.Name })
		}
		if len(found) == 1 {
			return found[0].Slug, nil
		}
		if len(found) > 1 {
			var slugs []string
			for _, p := range found {
				slugs = append(slugs, p.Slug)
			}
			return "", refuse(http.StatusConflict, "%d projects are named %s. Name one by its slug: %s.",
				len(found), short(ref), strings.Join(slugs, ", "))
		}
	}
	return "", refuse(http.StatusNotFound, "Project not found: %s", short(ref))
}

// ProjectSlug is the slug of the project with the id that a token names, "" when there is none or it
// cannot be read: the caller then reaches nothing by its project.
func (r *Resolver) ProjectSlug(ctx context.Context, id string) string {
	if r.Projects == nil {
		return ""
	}
	slug, err := r.Projects.ProjectSlug(ctx, id)
	if err != nil && ctx.Err() == nil {
		r.Log.Warn("the project of a caller's token could not be read; the caller counts as of none", "project", id, "error", err)
	}
	return slug
}

// list is the project list, at most projectsKept old, or read now.
func (r *Resolver) list(ctx context.Context, fresh bool) ([]agents.ProjectDecl, error) {
	r.mu.Lock()
	held, at := r.projects, r.readAt
	r.mu.Unlock()
	if !fresh && !at.IsZero() && time.Since(at) < projectsKept {
		return held, nil
	}
	read, err := r.Projects.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.projects, r.readAt = read, time.Now()
	r.mu.Unlock()
	return read, nil
}

// Repository is the id of a repository, by its name, in the project named, or in all when project
// is blank.
func (r *Resolver) Repository(ctx context.Context, project, ref string) (string, error) {
	if isUUID(ref) || r.Projects == nil {
		return ref, nil
	}
	var in []agents.ProjectDecl
	if strings.TrimSpace(project) != "" {
		if !isUUID(project) {
			var err error
			if project, err = r.slug(ctx, project); err != nil {
				return "", err
			}
		}
		in = []agents.ProjectDecl{{Slug: project}} // the git host takes the UUID too
	} else {
		var err error
		if in, err = r.list(ctx, false); err != nil {
			return "", r.unreachable("qits-projects", "repository", ref, err)
		}
	}
	var ids, names []string
	for _, p := range in {
		list, err := r.Projects.Repositories(ctx, p.Slug)
		if err != nil {
			return "", r.unreachable("qits-githost", "repository", ref, err)
		}
		for _, repo := range list {
			if strings.EqualFold(repo.Name, ref) {
				ids = append(ids, repo.ID)
				names = append(names, p.Slug+"/"+repo.Name)
			}
		}
	}
	switch len(ids) {
	case 0:
		return "", refuse(http.StatusNotFound, "Repository not found: %s", short(ref))
	case 1:
		return ids[0], nil
	}
	return "", refuse(http.StatusConflict, "%d repositories are named %s: %s. Name its project too, or give its id.",
		len(ids), short(ref), strings.Join(names, ", "))
}
