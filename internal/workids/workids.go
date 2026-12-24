// Package workids says what a work item is looked for by, whichever of its ids a partner names it by
// (qits-4935).
//
// A work item has two ids: a UUID and its qualified id (qits-123). A project has a UUID and a slug. A
// partner may send either. A qualified id and a slug never change and are never used again (qits-4866),
// so what one stands for may be kept for good.
//
// This service finds its rows by the readable ids (Ref). The UUIDs are still stored, and find the rows
// that lack a readable id and whatever a partner names by a UUID alone. Which UUID a qualified id
// stands for is asked of qits-projects only while such rows exist, or where a UUID has to be written.
// An id that cannot be looked up then is an error, never "no such item": the caller would start a
// second agent on the item, or settle an event that is owed.
package workids

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// maxKept is the most qualified ids IDs keeps.
const maxKept = 20_000

var uuidShaped = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// IsUUID tells whether id is a technical id.
func IsUUID(id string) bool { return uuidShaped.MatchString(id) }

var qualifiedShaped = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z-]*-[1-9][0-9]*$`)

// Qualified is id as qits-projects writes a qualified id, the slug (lower case) and the item's number;
// "" when id is none.
func Qualified(id string) string {
	if id = strings.TrimSpace(id); IsUUID(id) || !qualifiedShaped.MatchString(id) {
		return ""
	}
	return strings.ToLower(id)
}

// Slug is a project's slug as qits-projects writes it, "" for a UUID.
func Slug(ref string) string {
	if ref = strings.TrimSpace(ref); IsUUID(ref) {
		return ""
	}
	return strings.ToLower(ref)
}

// Ref is what the rows of a work item are found by. A row is the item's when it has QualifiedID; WorkID,
// the UUID, decides for a row that has no qualified id, and for every row when QualifiedID is "". The
// queries on agents and claims say the same.
type Ref struct{ QualifiedID, WorkID string }

// IsZero: no item is named.
func (r Ref) IsZero() bool { return r == Ref{} }

// Is tells whether two references are of one item, as far as they have an id in common.
func (r Ref) Is(o Ref) bool {
	if r.QualifiedID != "" && o.QualifiedID != "" {
		return r.QualifiedID == o.QualifiedID
	}
	return r.WorkID != "" && r.WorkID == o.WorkID
}

func (r Ref) String() string {
	if r.QualifiedID != "" {
		return r.QualifiedID
	}
	return r.WorkID
}

// RefOf reads an item's ids: id is either, and qualifiedID the readable one beside it, or "". It asks nobody.
func RefOf(id, qualifiedID string) Ref {
	id = strings.TrimSpace(id)
	r := Ref{QualifiedID: Qualified(qualifiedID)}
	switch q := Qualified(id); {
	case q != "":
		r.QualifiedID = q
	case IsUUID(id):
		r.WorkID = strings.ToLower(id)
	default:
		r.WorkID = id
	}
	return r
}

// IDs finds the UUIDs of work items, and keeps those of qualified ids. The zero value with Lookup
// set is ready.
type IDs struct {
	// Lookup asks qits-projects for the UUID of an item; found is false when it says there is none.
	Lookup func(ctx context.Context, ref string) (id string, found bool, err error)
	// Missing tells whether a row lacks its readable id, so that an item's UUID is needed to find it.
	// nil: there may be one.
	Missing func(ctx context.Context) (bool, error)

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

// Ref is what the rows of the item named by id, and by qualifiedID beside it, are found by. It asks
// qits-projects for the UUID of an item named by its qualified id alone, but only while a row needs it.
func (w *IDs) Ref(ctx context.Context, id, qualifiedID string) (Ref, error) {
	refs, err := w.Refs(ctx, []Ref{RefOf(id, qualifiedID)})
	if err != nil {
		return Ref{}, err
	}
	return refs[0], nil
}

// atOnce is how many items of a list are looked up at the same time.
const atOnce = 8

// Refs is Ref for a list. An item that is not there keeps its qualified id alone.
func (w *IDs) Refs(ctx context.Context, refs []Ref) ([]Ref, error) {
	incomplete := func(r Ref) bool { return r.QualifiedID != "" && r.WorkID == "" }
	if !slices.ContainsFunc(refs, incomplete) {
		return refs, nil
	}
	if w.Missing != nil {
		if missing, err := w.Missing(ctx); err != nil || !missing {
			return refs, err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed error
		ids    = map[string]string{}
		slots  = make(chan struct{}, atOnce)
	)
	for _, r := range refs {
		if !incomplete(r) {
			continue
		}
		mu.Lock()
		_, asked := ids[r.QualifiedID]
		ids[r.QualifiedID] += ""
		mu.Unlock()
		if asked {
			continue
		}
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			if ctx.Err() != nil {
				return
			}
			id, _, err := w.Find(ctx, r.QualifiedID)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if failed == nil {
					failed = &LookupError{Ref: r.QualifiedID, Err: err}
				}
				cancel()
				return
			}
			ids[r.QualifiedID] = id
		}()
	}
	wg.Wait()
	if failed == nil {
		failed = ctx.Err()
	}
	if failed != nil {
		return nil, failed
	}
	out := slices.Clone(refs)
	for i, r := range out {
		if incomplete(r) {
			out[i].WorkID = ids[r.QualifiedID]
		}
	}
	return out, nil
}

// LookupError: qits-projects could not be asked for the item Ref.
type LookupError struct {
	Ref string
	Err error
}

func (e *LookupError) Error() string { return e.Err.Error() }
func (e *LookupError) Unwrap() error { return e.Err }

// Short bounds a partner's text in a message.
func Short(ref string) string {
	if r := []rune(ref); len(r) > 100 {
		return string(r[:100])
	}
	return ref
}
