package agents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Partners name a work item by its UUID or its qualified id, and a project by its UUID or its slug
// (workids has the rules). Agents, claims and waits are found by the readable ids (workids.Ref, projectRef).

// complete gives an item of qits-projects the ids this service works with. An answer without the
// item's UUID is an error: nothing here may take it for "no such item". The project's UUID, when
// the answer names the project by its slug alone, is read from the project list.
func (c *ProjectsClient) complete(ctx context.Context, ref string, w *WorkItem) error {
	if trimSpace(w.ID) == "" || w.ID == w.QualifiedID {
		return fmt.Errorf("qits-projects answered the work item %s without its technical id", cut(ref, 100))
	}
	if uuidShaped.MatchString(w.ProjectID) {
		return nil
	}
	slug := trimSpace(w.ProjectSlug)
	if slug == "" {
		slug = trimSpace(w.ProjectID)
	}
	if slug == "" {
		return fmt.Errorf("qits-projects answered the work item %s without its project", cut(ref, 100))
	}
	id, found, err := c.ProjectID(ctx, slug)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("qits-projects lists no project %s", cut(slug, 100))
	}
	w.ProjectID = id
	return nil
}

// ProjectID is the UUID of the project with this slug; found = false when
// qits-projects lists none.
func (c *ProjectsClient) ProjectID(ctx context.Context, slug string) (id string, found bool, err error) {
	c.slugsMu.Lock()
	id, found = c.bySlug[slug]
	c.slugsMu.Unlock()
	if found {
		return id, true, nil
	}
	all, err := c.projects(ctx)
	if err != nil {
		return "", false, fmt.Errorf("the project %s could not be looked up: %w", cut(slug, 100), err)
	}
	read := make(map[string]string, len(all))
	for _, p := range all {
		read[p.Slug] = p.ID
	}
	c.slugsMu.Lock()
	c.bySlug = read
	c.slugsMu.Unlock()
	id, found = read[slug]
	return id, found, nil
}

func (s *Service) lookUpWork(ctx context.Context, ref string) (string, bool, error) {
	if s.Projects == nil {
		return "", false, errors.New("qits-projects is not configured")
	}
	w, found, err := s.Projects.WorkItem(ctx, ref)
	return w.ID, found, err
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

// projectRef is what the rows of a project are found by: its slug, and its UUID for a row without a slug
// or when the slug is "".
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

// has tells whether the project with this UUID and slug, each of which may be "", is p, as the queries do.
func (p projectRef) has(id, slug string) bool {
	if p.slug != "" && slug != "" {
		return p.slug == slug
	}
	return p.id != "" && strings.EqualFold(p.id, id)
}

// project is projectRefOf, with the slug this service holds of a project named by its UUID alone.
func (s *Service) project(ctx context.Context, id, slug string) (projectRef, error) {
	p := projectRefOf(id, slug)
	if p.slug != "" || p.id == "" {
		return p, nil
	}
	held, err := s.q.FindProjectSlug(ctx, p.id)
	if err != nil && !isNoRows(err) {
		return p, err
	}
	p.slug = held
	return p, nil
}

// projectID is the UUID of the project with this slug, "" when qits-projects lists none.
func (s *Service) projectID(ctx context.Context, slug string) (string, error) {
	if s.Projects == nil {
		return "", errors.New("qits-projects is not configured; the project " + cut(slug, 100) + " cannot be read")
	}
	all, err := s.Projects.ProjectSlugs(ctx)
	if err != nil {
		return "", fmt.Errorf("the project %s could not be looked up: %w", cut(slug, 100), err)
	}
	for id, of := range all {
		if of == slug {
			return id, nil
		}
	}
	return "", nil
}

// namedAgents are the ACTIVE agents of the project that a work item's assignee may name.
func (s *Service) namedAgents(ctx context.Context, p projectRef) ([]store.AgentWorktree, error) {
	return s.q.ListActiveNamedAgentsByProject(ctx, store.ListActiveNamedAgentsByProjectParams{ProjectSlug: p.slug, ProjectID: p.id})
}
