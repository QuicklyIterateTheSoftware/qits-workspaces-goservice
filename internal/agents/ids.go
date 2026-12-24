package agents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// A work item has two ids: a UUID, which this service stores and compares, and its qualified id
// (qits-123). A project has a UUID and a slug. A partner may send either. A qualified id and a slug
// never change and are never used again (qits-4866), so what one stands for may be kept for good.
// Only qits-projects says it: the qualified id a row carries came with its dispatch and proves
// nothing.
//
// Two ids are compared only as UUIDs. An id that cannot be resolved is an error, never "no such
// agent": the caller would start a second agent, or drop an event that is owed.

// maxWorkIDs is the most qualified ids WorkIDs keeps.
const maxWorkIDs = 20_000

// WorkIDs finds the UUIDs of work items, and keeps those of qualified ids. The zero value with
// Items set is ready.
type WorkIDs struct {
	Items interface {
		WorkItem(ctx context.Context, ref string) (WorkItem, bool, error)
	}

	mu  sync.Mutex
	ids map[string]string
}

// Find is the UUID, in lower case, of the item ref names by either id; found is false when
// qits-projects says there is none. A UUID costs no call and is not checked.
func (w *WorkIDs) Find(ctx context.Context, ref string) (id string, found bool, err error) {
	ref = trimSpace(ref)
	if uuidShaped.MatchString(ref) {
		return strings.ToLower(ref), true, nil
	}
	if ref == "" {
		return "", false, nil
	}
	w.mu.Lock()
	id, ok := w.ids[ref]
	w.mu.Unlock()
	if ok {
		return id, true, nil
	}
	if w.Items == nil {
		return "", false, errors.New("no work item lookup is configured; " + cut(ref, 100) + " cannot be read")
	}
	item, found, err := w.Items.WorkItem(ctx, ref)
	if err != nil {
		return "", false, fmt.Errorf("the work item %s could not be looked up: %w", cut(ref, 100), err)
	}
	if !found {
		return "", false, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ids == nil || len(w.ids) >= maxWorkIDs {
		w.ids = map[string]string{}
	}
	w.ids[ref] = strings.ToLower(item.ID)
	return w.ids[ref], true, nil
}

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
