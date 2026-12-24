// Package workids finds the UUID of a work item a partner names by its qualified id (qits-4935).
//
// A work item has two ids: a UUID, which this service stores and compares, and its qualified id
// (qits-123). A project has a UUID and a slug. A partner may send either. A qualified id and a slug
// never change and are never used again (qits-4866), so what one stands for may be kept for good.
// Only qits-projects says it: the qualified id a row of this service carries came with its dispatch
// and proves nothing.
//
// Two ids are compared only as UUIDs. An id that cannot be looked up is an error, never "no such
// item": the caller would start a second agent on the item, or settle an event that is owed.
package workids

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// maxKept is the most qualified ids IDs keeps.
const maxKept = 20_000

var uuidShaped = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// IsUUID tells whether id is a technical id.
func IsUUID(id string) bool { return uuidShaped.MatchString(id) }

// IDs finds the UUIDs of work items, and keeps those of qualified ids. The zero value with Lookup
// set is ready.
type IDs struct {
	// Lookup asks qits-projects for the UUID of an item; found is false when it says there is none.
	Lookup func(ctx context.Context, ref string) (id string, found bool, err error)

	mu  sync.Mutex
	ids map[string]string
}

// Find is the UUID, in lower case, of the item ref names by either id; found is false when
// qits-projects says there is none. A UUID costs no call and is not checked.
func (w *IDs) Find(ctx context.Context, ref string) (id string, found bool, err error) {
	ref = strings.TrimSpace(ref)
	if IsUUID(ref) {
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
	if w.Lookup == nil {
		return "", false, errors.New("no work item lookup is configured; " + Short(ref) + " cannot be read")
	}
	id, found, err = w.Lookup(ctx, ref)
	switch {
	case err != nil:
		return "", false, fmt.Errorf("the work item %s could not be looked up: %w", Short(ref), err)
	case !found:
		return "", false, nil
	case !IsUUID(id):
		return "", false, fmt.Errorf("the work item %s was answered without its technical id", Short(ref))
	}
	id = strings.ToLower(id)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ids == nil || len(w.ids) >= maxKept {
		w.ids = map[string]string{}
	}
	w.ids[ref] = id
	return id, true, nil
}

// Short bounds a partner's text in a message.
func Short(ref string) string {
	if r := []rune(ref); len(r) > 100 {
		return string(r[:100])
	}
	return ref
}
