package agents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Partners name a work item by its UUID or its qualified id, and a project by its UUID or its slug
// (workids has the rules). Agents, claims and waits are found by the readable ids (workids.Ref, projectRef).

// complete gives an item of qits-projects the ids this service works with. The item is known by its
// qualified id, and its UUID may be missing. An answer with neither is an error: nothing here may take it
// for "no such item".
func complete(ref string, w *WorkItem) error {
	if w.ID = trimSpace(w.ID); w.ID == w.QualifiedID && !uuidShaped.MatchString(w.ID) {
		w.ID = ""
	}
	if w.ref().IsZero() {
		return fmt.Errorf("qits-projects answered the work item %s without its ids", cut(ref, 100))
	}
	p := projectRefOf(w.ProjectID, w.ProjectSlug)
	if p.isZero() {
		return fmt.Errorf("qits-projects answered the work item %s without its project", cut(ref, 100))
	}
	w.ProjectID, w.ProjectSlug = p.id, p.slug
	return nil
}

// ProjectID asks the rows, then reads the project list. It is the one place that reads a project's
// id: qits-idp's claims and qits-system's leases name a project by it, and of a
// new project nobody else tells it (qits-4964).
func (c *ProjectsClient) ProjectID(ctx context.Context, slug string) (id string, found bool, err error) {
	c.slugsMu.Lock()
	id, found = c.bySlug[slug]
	c.slugsMu.Unlock()
	if found {
		return id, true, nil
	}
	if c.Rows != nil {
		if id, err := c.Rows.FindProjectIDBySlug(ctx, slug); err == nil && id != "" {
			c.slugsMu.Lock()
			defer c.slugsMu.Unlock()
			c.know(id, slug)
			return id, true, nil
		}
	}
	all, err := listProjects[struct{ ID, Slug string }](ctx, c)
	if err != nil {
		return "", false, fmt.Errorf("the project %s could not be looked up: %w", cut(slug, 100), err)
	}
	c.slugsMu.Lock()
	defer c.slugsMu.Unlock()
	for _, p := range all {
		if trimSpace(p.ID) == "" || trimSpace(p.Slug) == "" {
			return "", false, errors.New("qits-projects listed a project without its id or its slug")
		}
		c.know(p.ID, p.Slug)
	}
	id, found = c.bySlug[slug]
	return id, found, nil
}

// ref is what the rows of the item are found by, as far as the answer says it.
func (w WorkItem) ref() workids.Ref { return workids.RefOf(w.ID, w.QualifiedID) }

// LookUp is the Lookup of a workids.IDs that asks projects.
func LookUp(projects interface {
	WorkItem(ctx context.Context, ref string) (WorkItem, bool, error)
}) func(ctx context.Context, ref string) (workids.Ref, bool, error) {
	return func(ctx context.Context, ref string) (workids.Ref, bool, error) {
		w, found, err := projects.WorkItem(ctx, ref)
		return w.ref(), found, err
	}
}

func (s *Service) lookUpWork(ctx context.Context, ref string) (workids.Ref, bool, error) {
	if s.Projects == nil {
		return workids.Ref{}, false, errors.New("qits-projects is not configured")
	}
	return LookUp(s.Projects)(ctx, ref)
}

// workRef is what the agents of the work item a request names by either id are found by.
func (s *Service) workRef(ctx context.Context, ref string) (workids.Ref, error) {
	refs, err := s.workRefs(ctx, []string{ref})
	if err != nil {
		return workids.Ref{}, err
	}
	return refs[0], nil
}

func (s *Service) workRefs(ctx context.Context, refs []string) ([]workids.Ref, error) {
	in := make([]workids.Ref, len(refs))
	for i, ref := range refs {
		in[i] = workids.RefOf(ref, "")
	}
	out, err := s.workIDs.Refs(ctx, in)
	var failed *workids.LookupError
	if errors.As(err, &failed) && !errors.Is(err, context.Canceled) {
		s.log().Warn("a work item could not be looked up", "item", cut(failed.Ref, 100), "error", failed.Err)
		return nil, &lifecycle.Refusal{Status: http.StatusServiceUnavailable,
			Message: "qits-projects could not be asked for work item " + cut(failed.Ref, 100) + "; try again shortly."}
	}
	return out, err
}

// workOf is what the other agents of a's work item are found by.
func workOf(a store.AgentWorktree) workids.Ref {
	return workids.Ref{QualifiedID: deref(a.WorkQualifiedID), WorkID: deref(a.WorkID)}
}

// eventRef is what the rows of the item an event names are found by: by id, by its qualified id in the
// place of id, or by its qualified id alone. An item that has to be looked up and cannot be is an error,
// for which the event is delivered again.
func (s *Service) eventRef(ctx context.Context, id, qualifiedID string) (workids.Ref, error) {
	return s.workIDs.Ref(ctx, id, qualifiedID)
}

// eventRefs are eventRef for a list an event names by ids, by qualified ids beside them, or by those alone.
func (s *Service) eventRefs(ctx context.Context, ids, qualifiedIDs []string) ([]workids.Ref, error) {
	var refs []workids.Ref
	switch {
	case len(ids) == len(qualifiedIDs):
		// Whether both lists have one order does not matter: together the pairs name every item.
		for i := range ids {
			refs = append(refs, workids.RefOf(ids[i], qualifiedIDs[i]))
		}
	case len(qualifiedIDs) > 0:
		for _, q := range qualifiedIDs {
			refs = append(refs, workids.RefOf(q, ""))
		}
	default:
		for _, id := range ids {
			refs = append(refs, workids.RefOf(id, ""))
		}
	}
	return s.workIDs.Refs(ctx, refs)
}

// projectRef names a project. Its rows are found by the slug alone; the UUID is for what has to name it by
// that: a token's claim or context, and the lookup of the slug. Each may be "".
type projectRef struct{ slug, id string }

// projectRefOf reads a project's ids: id is either, and slug the readable one beside it, or "".
func projectRefOf(id, slug string) projectRef {
	id = trimSpace(id)
	p := projectRef{slug: workids.Slug(slug)}
	if uuidShaped.MatchString(id) {
		p.id = strings.ToLower(id)
	} else if id != "" {
		p.slug = workids.Slug(id)
	}
	return p
}

func (p projectRef) isZero() bool { return p == projectRef{} }

// projectID is the UUID of the project with this slug, "" when qits-projects lists none.
func (s *Service) projectID(ctx context.Context, slug string) (string, error) {
	if s.Projects == nil {
		return "", errors.New("qits-projects is not configured; the project " + cut(slug, 100) + " cannot be read")
	}
	id, _, err := s.Projects.ProjectID(ctx, slug)
	return id, err
}

// knownProjectID is the UUID to write beside the slug of p in a new row (store.KeepAgentProjectID), "" when
// nobody tells it now: the row does without.
func (s *Service) knownProjectID(ctx context.Context, p projectRef) string {
	if p.id != "" {
		return p.id
	}
	id, err := s.projectID(ctx, p.slug)
	if err != nil {
		s.log().Info("an agent's row gets no project UUID: it could not be read", "project", p.slug, "error", err)
	}
	return id
}

// projectSlug is the slug of the project with this UUID, "" when qits-projects has none.
func (s *Service) projectSlug(ctx context.Context, id string) (string, error) {
	if s.Projects == nil {
		return "", errors.New("qits-projects is not configured; the project " + cut(id, 100) + " cannot be read")
	}
	return s.Projects.ProjectSlug(ctx, id)
}

// projectNamed is p with its slug, which is looked up when p has the UUID alone. It stays "" for a project
// that is not there.
func (s *Service) projectNamed(ctx context.Context, p projectRef) (projectRef, error) {
	if p.slug != "" || p.id == "" {
		return p, nil
	}
	slug, err := s.projectSlug(ctx, p.id)
	p.slug = workids.Slug(slug)
	return p, err
}

// isOfProject tells whether the agent's row names the project of the item; false while that cannot be read.
func (s *Service) isOfProject(ctx context.Context, a store.AgentWorktree, item WorkItem) bool {
	p, err := s.projectNamed(ctx, projectRefOf(item.ProjectID, item.ProjectSlug))
	return err == nil && p.slug != "" && p.slug == deref(a.ProjectSlug)
}

// members are the agents of an item's project: only for them a name alone says who holds the item.
type members map[uuid.UUID]bool

func membersOf(roster []store.AgentWorktree) members {
	m := members{}
	for _, a := range roster {
		m[a.ID] = true
	}
	return m
}

// holds tells whether a is the holder h of an item of the project m are of: by its id in every project, by
// a name alone only in that one.
func (m members) holds(a store.AgentWorktree, h assignee) bool {
	return (!h.nameAlone() || m[a.ID]) && standingMatchesAssignee(a, h)
}

// withHolders is roster with the ACTIVE named agents of other projects, and the dispatched ones, that one of
// holders names by its id.
func (s *Service) withHolders(ctx context.Context, roster []store.AgentWorktree, holders ...assignee) ([]store.AgentWorktree, error) {
	in := membersOf(roster)
	for _, h := range holders {
		id, err := uuid.Parse(trimSpace(deref(h.id)))
		if err != nil || in[id] || !h.isAgent(id) {
			continue
		}
		a, found, err := s.getAgent(ctx, id)
		if err != nil {
			return nil, err
		}
		if found && holdsClaims(a) && a.State == apigen.AgentStateActive.String() {
			in[id] = true
			roster = append(roster, a)
		}
	}
	return roster, nil
}

// mentioned are the ACTIVE named agents an `@name` on an item, or on a review thread of one, is for: those
// of the project; those of other projects that hold one of items; and, when the project has no agent of the
// name, the one agent that has it in all projects.
func (s *Service) mentioned(ctx context.Context, project projectRef, mentions []string, items ...workids.Ref) ([]store.AgentWorktree, error) {
	if len(mentions) == 0 || project.isZero() {
		return nil, nil
	}
	roster, err := s.namedAgents(ctx, project)
	if err != nil {
		return nil, err
	}
	own := membersOf(roster)
	holders := map[uuid.UUID]bool{}
	for _, item := range items {
		if item.IsZero() {
			continue
		}
		claims, err := s.openClaimsOn(ctx, item)
		if err != nil {
			return nil, err
		}
		for _, c := range claims {
			holders[c.AgentID] = true
		}
	}
	var out []store.AgentWorktree
	for i, m := range mentions {
		if i == maxMentions {
			break
		}
		name := strings.ToLower(trimSpace(m))
		if name == "" {
			continue
		}
		here := false
		for _, a := range roster {
			if strings.ToLower(trimSpace(deref(a.AgentName))) == name {
				here = true
				out = append(out, a)
			}
		}
		everywhere, err := s.q.ListActiveNamedAgentsByName(ctx, name)
		if err != nil {
			return nil, err
		}
		for _, a := range everywhere {
			if !own[a.ID] && (holders[a.ID] || !here && len(everywhere) == 1) {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

// namedAgents are the ACTIVE agents of the project that a work item's assignee may name.
func (s *Service) namedAgents(ctx context.Context, p projectRef) ([]store.AgentWorktree, error) {
	p, err := s.projectNamed(ctx, p)
	if err != nil {
		return nil, err
	}
	return s.q.ListActiveNamedAgentsByProject(ctx, p.slug)
}

// FillProjects lists what a workspace is filled with on its node (qits-5400): each project with its
// wrapper, <slug>-<slug>. A project without one yet has nothing to link and is left out.
func (c *ProjectsClient) FillProjects(ctx context.Context) ([]workspacefill.Project, error) {
	all, err := listProjects[struct{ ID, Slug string }](ctx, c)
	if err != nil {
		return nil, err
	}
	out := make([]workspacefill.Project, 0, len(all))
	for _, p := range all {
		if trimSpace(p.ID) == "" || trimSpace(p.Slug) == "" {
			return nil, errors.New("qits-projects listed a project without its id or its slug")
		}
		repos, err := c.Repositories(ctx, p.Slug)
		if err != nil {
			return nil, err
		}
		for _, r := range repos {
			if strings.EqualFold(trimSpace(r.Name), p.Slug+"-"+p.Slug) {
				out = append(out, workspacefill.Project{ID: p.ID, Slug: p.Slug, Wrapper: trimSpace(r.Name)})
			}
		}
	}
	return out, nil
}
