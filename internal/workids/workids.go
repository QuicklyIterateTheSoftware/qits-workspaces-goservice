// Package workids says what a work item is looked for by, whichever of its ids a partner names it by
// (qits-4935).
//
// A work item has two ids: a UUID and its qualified id (qits-123). A project has a UUID and a slug. A
// partner may send either. A qualified id and a slug never change and are never used again (qits-4866),
// so what one stands for may be kept for good.
//
// This service finds its rows by the readable ids (Ref). The UUIDs are still stored, and find the rows
// that lack a readable id and whatever a partner names by a UUID alone. Which UUID a qualified id
// stands for, or which qualified id a UUID, is asked of qits-projects only while such rows exist, or
// where a UUID is written. qits-projects need not say an item's UUID (qits-4935).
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

// ProjectOf is the slug of the project of the item with this qualified id, "" when it is none. A slug may
// have a '-' of its own; the number has none.
func ProjectOf(qualifiedID string) string {
	q := Qualified(qualifiedID)
	if q == "" {
		return ""
	}
	return q[:strings.LastIndexByte(q, '-')]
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

// IDs finds the other id of a work item, and keeps what qits-projects said. The zero value with Lookup
// set is ready.
//
// qits-projects may answer an item without its UUID. A row that has the UUID alone is then found from
// the other side: the UUIDs of such rows (Unnamed) are asked for their qualified ids.
type IDs struct {
	// Lookup asks qits-projects for both ids of the item ref names by either; found is false when it
	// says there is none. The UUID may be missing, and then it is "".
	Lookup func(ctx context.Context, ref string) (ids Ref, found bool, err error)
	// Missing tells whether a row lacks its readable id, so that an item's UUID is needed to find it.
	// nil: there may be one.
	Missing func(ctx context.Context) (bool, error)
	// Unnamed lists what such rows name their items by. nil: there are none.
	Unnamed func(ctx context.Context) ([]string, error)
	// Unlinked tells whether a row has the readable id alone, so that an item named by its UUID needs
	// its qualified id to find it. nil: there is none.
	Unlinked func(ctx context.Context) (bool, error)

	mu sync.Mutex
	// ids are the items by their qualified ids, and names the qualified ids by UUID, "" for one that is
	// not there.
	ids   map[string]Ref
	names map[string]string
}

// keep stores v, in a map that is begun again when it is full.
func keep[V any](m *map[string]V, k string, v V) {
	if *m == nil || len(*m) >= maxKept {
		*m = map[string]V{}
	}
	(*m)[k] = v
}

func (w *IDs) ask(ctx context.Context, ref string) (Ref, bool, error) {
	if w.Lookup == nil {
		return Ref{}, false, errors.New("no work item lookup is configured; " + Short(ref) + " cannot be read")
	}
	r, found, err := w.Lookup(ctx, ref)
	if err != nil {
		return Ref{}, false, fmt.Errorf("the work item %s could not be looked up: %w", Short(ref), err)
	}
	return r, found, nil
}

// Find is the item ref names by either id; found is false when qits-projects says there is none. The
// UUID is in lower case, and "" when qits-projects does not say it. A UUID costs no call and is not
// checked, and nothing is said of its qualified id.
func (w *IDs) Find(ctx context.Context, ref string) (item Ref, found bool, err error) {
	ref = strings.TrimSpace(ref)
	if IsUUID(ref) {
		return Ref{WorkID: strings.ToLower(ref)}, true, nil
	}
	if ref == "" {
		return Ref{}, false, nil
	}
	w.mu.Lock()
	item, ok := w.ids[ref]
	w.mu.Unlock()
	if ok {
		return item, true, nil
	}
	said, found, err := w.ask(ctx, ref)
	if err != nil || !found {
		return Ref{}, false, err
	}
	if IsUUID(said.WorkID) {
		item.WorkID = strings.ToLower(said.WorkID)
	}
	item.QualifiedID = Qualified(said.QualifiedID)
	if item.IsZero() {
		return Ref{}, false, fmt.Errorf("the work item %s was answered without its ids", Short(ref))
	}
	if item.QualifiedID == "" {
		item.QualifiedID = Qualified(ref)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	keep(&w.ids, ref, item)
	return item, true, nil
}

// Name is the qualified id of the item with this UUID, "" when qits-projects says there is none.
func (w *IDs) Name(ctx context.Context, id string) (string, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	w.mu.Lock()
	name, ok := w.names[id]
	w.mu.Unlock()
	if ok {
		return name, nil
	}
	said, found, err := w.ask(ctx, id)
	if err != nil {
		return "", err
	}
	if found {
		name = Qualified(said.QualifiedID)
		if name == "" {
			return "", fmt.Errorf("the work item %s was answered without its qualified id", Short(id))
		}
		if said.WorkID != "" && !strings.EqualFold(said.WorkID, id) {
			return "", fmt.Errorf("another work item was answered for %s", Short(id))
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	keep(&w.names, id, name)
	return name, nil
}

// Among finds, for each qualified id, the one of held that names its item: held are UUIDs, or qualified
// ids that stand in a UUID's place. An item none of them names is left out. One that cannot be looked up is
// a LookupError, for it may be the one.
func (w *IDs) Among(ctx context.Context, held []string) (map[string]string, error) {
	names, err := each(ctx, held, func(ctx context.Context, id string) (string, error) {
		if q := Qualified(id); q != "" || !IsUUID(id) {
			return q, nil
		}
		return w.Name(ctx, id)
	})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for id, name := range names {
		if name != "" {
			out[name] = id
		}
	}
	return out, nil
}

// Ref is what the rows of the item named by id, and by qualifiedID beside it, are found by. It asks
// qits-projects for the other id of an item named by one alone, but only while a row needs it.
func (w *IDs) Ref(ctx context.Context, id, qualifiedID string) (Ref, error) {
	refs, err := w.Refs(ctx, []Ref{RefOf(id, qualifiedID)})
	if err != nil {
		return Ref{}, err
	}
	return refs[0], nil
}

// atOnce is how many items of a list are looked up at the same time.
const atOnce = 8

// Refs is Ref for a list. An item that is not there keeps the id it has.
func (w *IDs) Refs(ctx context.Context, refs []Ref) ([]Ref, error) {
	var named, linked []string
	for _, r := range refs {
		switch {
		case r.QualifiedID != "" && r.WorkID == "":
			named = append(named, r.QualifiedID)
		case r.QualifiedID == "" && IsUUID(r.WorkID):
			linked = append(linked, r.WorkID)
		}
	}
	workIDs, err := w.workIDs(ctx, named)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	if len(linked) > 0 && w.Unlinked != nil {
		unlinked, err := w.Unlinked(ctx)
		if err != nil {
			return nil, err
		}
		if unlinked {
			if names, err = each(ctx, linked, w.Name); err != nil {
				return nil, err
			}
		}
	}
	out := slices.Clone(refs)
	for i, r := range out {
		switch {
		case r.WorkID == "":
			out[i].WorkID = workIDs[r.QualifiedID]
		case r.QualifiedID == "":
			out[i].QualifiedID = names[r.WorkID]
		}
	}
	return out, nil
}

// workIDs are the UUIDs that rows without a readable id have of the items with these qualified ids.
func (w *IDs) workIDs(ctx context.Context, named []string) (map[string]string, error) {
	if len(named) == 0 {
		return nil, nil
	}
	if w.Missing != nil {
		if missing, err := w.Missing(ctx); err != nil || !missing {
			return nil, err
		}
	}
	var mu sync.Mutex
	unsaid := false
	ids, err := each(ctx, named, func(ctx context.Context, q string) (string, error) {
		item, found, err := w.Find(ctx, q)
		if err == nil && found && item.WorkID == "" {
			mu.Lock()
			unsaid = true
			mu.Unlock()
		}
		return item.WorkID, err
	})
	if err != nil || !unsaid || w.Unnamed == nil {
		return ids, err
	}
	held, err := w.Unnamed(ctx)
	if err != nil {
		return nil, err
	}
	among, err := w.Among(ctx, held)
	if err != nil {
		return nil, err
	}
	for q, id := range ids {
		if id == "" {
			ids[q] = among[q]
		}
	}
	return ids, nil
}

// each asks for every one of refs, once and a few at a time. The first that fails is a LookupError.
func each(ctx context.Context, refs []string, ask func(context.Context, string) (string, error)) (map[string]string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed error
		out    = map[string]string{}
		slots  = make(chan struct{}, atOnce)
	)
	asked := map[string]bool{}
	for _, ref := range refs {
		if asked[ref] {
			continue
		}
		asked[ref] = true
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			if ctx.Err() != nil {
				return
			}
			said, err := ask(ctx, ref)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if failed == nil {
					failed = &LookupError{Ref: ref, Err: err}
				}
				cancel()
				return
			}
			out[ref] = said
		}()
	}
	wg.Wait()
	if failed == nil {
		failed = ctx.Err()
	}
	if failed != nil {
		return nil, failed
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
