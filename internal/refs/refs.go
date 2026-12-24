// Package refs turns the readable ids of a request into the technical ones the handlers use: a
// work item's qualified id (qits-123), a project's slug or name, a repository's name, and for an
// agent the work item it works on. There is one resolver per kind. Wrap applies them to the path,
// query and body fields of a route, before the handler, so that every check of the handler is made
// on the resolved object. A technical id passes as it is, and costs no call to another service.
// What a partner compares by is its own business: the answers give both ids (qits-4935).
package refs

import (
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
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Projects is what the resolver asks the owning services. *agents.ProjectsClient is one.
type Projects interface {
	WorkItem(ctx context.Context, ref string) (agents.WorkItem, bool, error)
	ListProjects(ctx context.Context) ([]agents.ProjectDecl, error)
	Repositories(ctx context.Context, projectID string) ([]lifecycle.Repository, error)
}

// Resolver resolves ids.
type Resolver struct {
	Queries  *store.Queries
	Projects Projects
	Log      *slog.Logger

	mu       sync.Mutex
	projects []agents.ProjectDecl
	readAt   time.Time
	// listed are the work items of the lists.
	listed workids.IDs
}

// New is a Resolver that asks projects; nil resolves nothing, and every id passes as it is.
func New(q *store.Queries, projects Projects, log *slog.Logger) *Resolver {
	r := &Resolver{Queries: q, Projects: projects, Log: log}
	if projects != nil {
		r.listed.Lookup = agents.LookupWorkID(projects)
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
// its id, for the one ACTIVE agent that works on it. The agent is selected by the item's id alone:
// the qualified id an agent carries came with its dispatch and proves nothing. A UUID that names
// neither passes as it is: the handler answers it as an unknown agent.
func (r *Resolver) Agent(ctx context.Context, ref string) (string, error) {
	work := ref
	switch {
	case isUUID(ref):
		if _, err := r.Queries.GetAgent(ctx, uuid.MustParse(ref)); !errors.Is(err, pgx.ErrNoRows) {
			return ref, nil // an agent; or the handler meets the same error
		}
		work = strings.ToLower(ref)
	case r.Projects == nil:
		return ref, nil // the handler answers it as an unknown agent
	default:
		var err error
		if work, err = r.Work(ctx, ref); err != nil {
			return "", err
		}
	}
	found, err := r.Queries.FindActiveAgentByWork(ctx, &work)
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

// Work is the id of a work item, by its qualified id.
func (r *Resolver) Work(ctx context.Context, ref string) (string, error) {
	item, err := r.item(ctx, ref)
	return item.ID, err
}

// atOnce is how many items of a list are looked up at the same time.
const atOnce = 8

// works are the ids of the work items a list names by their qualified ids. The list asks which of the
// items have an agent, and qits-projects sends all it shows, within three seconds: they are looked up
// side by side, and each once for good. An item that is not there any more has no agent, so it is
// left as it is and matches none, as an unknown id does; the others keep their answer. An item that
// could not be looked up fails the list: left out, it would read as "no agent works on it".
func (r *Resolver) works(ctx context.Context, refs []string) (map[string]string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed error
		out    = make(map[string]string, len(refs))
		slots  = make(chan struct{}, atOnce)
	)
	for _, ref := range refs {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			if ctx.Err() != nil {
				return
			}
			id, found, err := r.listed.Find(ctx, ref)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil && failed == nil:
				failed = r.unreachable("qits-projects", "work item", ref, err)
				cancel()
			case err != nil:
			case found:
				out[ref] = id
			default:
				r.Log.Info("a list names a work item qits-projects does not know; no agent is answered for it", "ref", short(ref))
				out[ref] = ref
			}
		}()
	}
	wg.Wait()
	if failed == nil {
		failed = ctx.Err()
	}
	return out, failed
}

// item is the work item ref names; of a technical id it holds only the id.
func (r *Resolver) item(ctx context.Context, ref string) (agents.WorkItem, error) {
	if isUUID(ref) {
		return agents.WorkItem{ID: strings.ToLower(ref)}, nil
	}
	if r.Projects == nil {
		return agents.WorkItem{ID: ref}, nil
	}
	item, found, err := r.Projects.WorkItem(ctx, ref)
	if err != nil {
		return item, r.unreachable("qits-projects", "work item", ref, err)
	}
	if !found {
		return item, refuse(http.StatusNotFound, "Work item not found: %s", short(ref))
	}
	return item, nil
}

// Project is the id of a project, by its slug, else its name, in any case.
func (r *Resolver) Project(ctx context.Context, ref string) (string, error) {
	if isUUID(ref) || r.Projects == nil {
		return ref, nil
	}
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
			return found[0].ID, nil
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

// PlatformProject is the id of the project with the slug desk.PlatformProject,
// exactly; "" when there is none or the list cannot be read.
func (r *Resolver) PlatformProject(ctx context.Context) string {
	if r.Projects == nil {
		return ""
	}
	all, err := r.list(ctx, false)
	if err != nil {
		r.Log.Warn("the platform's project could not be read; its desk is held to its own project", "error", err)
		return ""
	}
	for _, p := range all {
		if p.Slug == desk.PlatformProject {
			return p.ID
		}
	}
	return ""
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
		id, err := r.Project(ctx, project)
		if err != nil {
			return "", err
		}
		in = []agents.ProjectDecl{{ID: id, Slug: project}}
	} else {
		var err error
		if in, err = r.list(ctx, false); err != nil {
			return "", r.unreachable("qits-projects", "repository", ref, err)
		}
	}
	var ids, names []string
	for _, p := range in {
		list, err := r.Projects.Repositories(ctx, p.ID)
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
