package agents

import (
	"context"
	"errors"
	"fmt"
)

// Partners name a work item by its UUID or its qualified id, and a project by its UUID or its slug
// (workids has the rules). What comes from qits-projects is given its UUIDs here.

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
	id, err := c.projectID(ctx, slug)
	if err != nil {
		return err
	}
	w.ProjectID = id
	return nil
}

// projectID is the UUID of the project with this slug.
func (c *ProjectsClient) projectID(ctx context.Context, slug string) (string, error) {
	c.slugsMu.Lock()
	id, ok := c.bySlug[slug]
	c.slugsMu.Unlock()
	if ok {
		return id, nil
	}
	all, err := c.projects(ctx)
	if err != nil {
		return "", fmt.Errorf("the project %s could not be looked up: %w", cut(slug, 100), err)
	}
	read := make(map[string]string, len(all))
	for _, p := range all {
		read[p.Slug] = p.ID
	}
	c.slugsMu.Lock()
	c.bySlug = read
	c.slugsMu.Unlock()
	if id, ok := read[slug]; ok {
		return id, nil
	}
	return "", fmt.Errorf("qits-projects lists no project %s", cut(slug, 100))
}

// LookupWorkID is how workids.IDs finds an item through projects.
func LookupWorkID(projects interface {
	WorkItem(ctx context.Context, ref string) (WorkItem, bool, error)
}) func(ctx context.Context, ref string) (string, bool, error) {
	return func(ctx context.Context, ref string) (string, bool, error) {
		w, found, err := projects.WorkItem(ctx, ref)
		return w.ID, found, err
	}
}

func (s *Service) lookUpWork(ctx context.Context, ref string) (string, bool, error) {
	if s.Projects == nil {
		return "", false, errors.New("qits-projects is not configured")
	}
	return LookupWorkID(s.Projects)(ctx, ref)
}

// eventWork is the UUID of the item an event names by id, by its qualified id in the place of id, or
// by its qualified id alone. It is "" for an event that names none, and for an item qits-projects does
// not know: the event says nothing to an agent, and the reconcile settles what is left. An item that
// cannot be looked up is an error, for which the event is delivered again.
func (s *Service) eventWork(ctx context.Context, eventID, id, qualifiedID string) (string, error) {
	ref := trimSpace(id)
	if ref == "" {
		ref = trimSpace(qualifiedID)
	}
	if ref == "" {
		return "", nil
	}
	found, ok, err := s.workIDs.Find(ctx, ref)
	if err != nil {
		return "", err
	}
	if !ok {
		s.log().Warn("an event names a work item qits-projects does not know; ignored for it", "event", eventID, "item", cut(ref, 100))
		return "", nil
	}
	return found, nil
}

// eventWorks are the UUIDs of the items a list of an event names by ids, or else by qualified ids.
func (s *Service) eventWorks(ctx context.Context, eventID string, ids, qualifiedIDs []string) ([]string, error) {
	if len(ids) == 0 {
		ids = qualifiedIDs
	}
	out := make([]string, 0, len(ids))
	for _, ref := range ids {
		id, err := s.eventWork(ctx, eventID, ref, "")
		if err != nil {
			return nil, err
		}
		if id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}

// eventProject is the UUID of the project an event names by id, by its slug in the place of id, or by
// its slug alone; "" when the event names none. known is false for a project qits-projects does not
// list, which has no agent here.
func (s *Service) eventProject(ctx context.Context, id, slug string) (_ string, known bool, _ error) {
	ref := trimSpace(id)
	if ref == "" {
		ref = trimSpace(slug)
	}
	if ref == "" || uuidShaped.MatchString(ref) {
		return ref, true, nil
	}
	if s.Projects == nil {
		return "", false, errors.New("qits-projects is not configured; the project " + cut(ref, 100) + " cannot be read")
	}
	all, err := s.Projects.ProjectSlugs(ctx)
	if err != nil {
		return "", false, fmt.Errorf("the project %s could not be looked up: %w", cut(ref, 100), err)
	}
	for id, slug := range all {
		if slug == ref {
			return id, true, nil
		}
	}
	return "", false, nil
}
