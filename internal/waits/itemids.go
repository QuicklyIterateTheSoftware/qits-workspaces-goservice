package waits

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// An event about a work item names it by its UUID in entityId, by its qualified id there, or by
// qualifiedId alone; a wait's selection names it at entityId by either (qits-4935). The selections stay
// as they were declared, and the event is read in each of the ways it could have been written. Both
// ids are of the same item, so no selection takes another one's event for it. qits-projects need not say
// an item's UUID: the UUIDs the OPEN waits name are then asked for their qualified ids (waitedFor).

// pathEntityID and the field of the readable id beside it.
const (
	pathEntityID    = "entityId"
	pathQualifiedID = "qualifiedId"
)

// itemFields are an event's ids of work items, each with the readable one beside it.
var itemFields = [][2]string{{pathEntityID, pathQualifiedID}, {"rootEntityId", "rootQualifiedId"}}

// itemEvent is an event's payload by the ids it names its work items by.
type itemEvent struct {
	// technical names them by their UUIDs, and by their qualified ids beside those.
	technical any
	// views are the ways a selection may read the payload: as it came, by the UUIDs, by the qualified
	// ids. An event that names no work item has only the first.
	views []any
}

// itemEventOf reads an event of qits-projects about work items. An item it names by its qualified id
// only, and that cannot be looked up, is an error: the event stays owed, for no wait may be left open
// by it. An item that is not there has no UUID, and only the selections that name it as the event does
// match.
func (s *Service) itemEventOf(ctx context.Context, name string, tree any) (itemEvent, error) {
	asIs := itemEvent{technical: tree, views: []any{tree}}
	obj, ok := tree.(map[string]any)
	if !ok || !strings.HasPrefix(name, "Entity") {
		return asIs, nil
	}
	open := &waitedFor{s: s, event: name}
	technical, err := s.withItemIDs(ctx, open, obj, true)
	if err != nil {
		return asIs, err
	}
	readable, err := s.withItemIDs(ctx, open, obj, false)
	if err != nil {
		return asIs, err
	}
	return itemEvent{technical: technical, views: []any{tree, technical, readable}}, nil
}

// withItemIDs is the payload with the UUIDs of its items in their id fields, or their qualified ids.
func (s *Service) withItemIDs(ctx context.Context, open *waitedFor, obj map[string]any, technical bool) (map[string]any, error) {
	out, err := s.oneWithItemIDs(ctx, open, obj, technical)
	if err != nil {
		return nil, err
	}
	if entities, ok := obj["entities"].([]any); ok {
		all := make([]any, len(entities))
		for i, e := range entities {
			all[i] = e
			if eo, ok := e.(map[string]any); ok {
				if all[i], err = s.oneWithItemIDs(ctx, open, eo, technical); err != nil {
					return nil, err
				}
			}
		}
		out["entities"] = all
	}
	return out, nil
}

func (s *Service) oneWithItemIDs(ctx context.Context, open *waitedFor, obj map[string]any, technical bool) (map[string]any, error) {
	out := maps.Clone(obj)
	for _, f := range itemFields {
		id, _ := text(obj, f[0])
		qualified, _ := text(obj, f[1])
		id, qualified = javaTrim(id), javaTrim(qualified)
		if !workids.IsUUID(id) && id != "" {
			qualified = id
			if _, ok := text(obj, f[1]); !ok {
				out[f[1]] = id
			}
		}
		if qualified == "" && workids.IsUUID(id) {
			name, err := open.name(ctx, id)
			if err != nil {
				return nil, err
			}
			if qualified = name; name != "" {
				out[f[1]] = name
			}
		}
		switch {
		case qualified == "":
		case !technical:
			out[f[0]] = qualified
		case !workids.IsUUID(id):
			found, ok, err := s.workIDs.Find(ctx, qualified)
			if err != nil {
				return nil, err
			}
			if !ok {
				s.log().Warn("an event names a work item qits-projects does not know", "item", bounded(qualified, maxEcho))
				continue
			}
			if found.WorkID == "" {
				if found.WorkID, err = open.uuid(ctx, qualified); err != nil {
					return nil, err
				}
			}
			if found.WorkID != "" {
				out[f[0]] = found.WorkID
			}
		}
	}
	return out, nil
}

// waitedFor is what the OPEN waits on an event name their items by. It is read when an id is missing.
type waitedFor struct {
	s     *Service
	event string

	read bool
	// uuids are the technical ids, those that no row has the qualified id of, and byName the others.
	uuids  []string
	byName map[string]string
	// readable: a wait names an item by its qualified id.
	readable bool
}

func (w *waitedFor) load(ctx context.Context) error {
	if w.read {
		return nil
	}
	rows, err := w.s.q.ListOpenWaitsNamingItems(ctx, w.event)
	if err != nil {
		return err
	}
	w.byName = map[string]string{}
	for _, r := range rows {
		sel, _ := storedSelection(r.Selection)
		if sel == nil {
			continue
		}
		id, name := deref(r.SubjectID), workids.Qualified(deref(r.SubjectQualifiedID))
		if name != "" && workids.IsUUID(id) {
			w.byName[name] = id
		}
		for _, group := range sel.When {
			for _, c := range group {
				field := c.Path[strings.LastIndexByte(c.Path, '.')+1:]
				if !slices.ContainsFunc(itemFields, func(f [2]string) bool { return field == f[0] || field == f[1] }) {
					continue
				}
				if workids.IsUUID(c.Value) && (name == "" || !strings.EqualFold(c.Value, id)) {
					w.uuids = append(w.uuids, c.Value)
				}
				w.readable = w.readable || workids.Qualified(c.Value) != ""
			}
		}
	}
	w.read = true
	return nil
}

// uuid is the UUID a wait names the item with this qualified id by, "" when none does.
func (w *waitedFor) uuid(ctx context.Context, qualified string) (string, error) {
	if err := w.load(ctx); err != nil {
		return "", err
	}
	qualified = workids.Qualified(qualified)
	if id := w.byName[qualified]; id != "" {
		return id, nil
	}
	among, err := w.s.workIDs.Among(ctx, w.uuids)
	return among[qualified], err
}

// name is the qualified id of the item with this UUID, when a wait names one by such an id; else "".
func (w *waitedFor) name(ctx context.Context, id string) (string, error) {
	if err := w.load(ctx); err != nil || !w.readable {
		return "", err
	}
	return w.s.workIDs.Name(ctx, id)
}

// matchedView is the way of reading the event the selection matches; false when it matches none.
func (e itemEvent) matchedView(sel selection.Selection, name string) (any, bool) {
	for _, tree := range e.views {
		if selection.Matches(sel, name, tree) {
			return tree, true
		}
	}
	return nil, false
}

func (s *Service) lookUpWork(ctx context.Context, ref string) (workids.Ref, bool, error) {
	if s.WorkItems == nil {
		return workids.Ref{}, false, errors.New("qits-projects is not configured")
	}
	item, found, err := s.WorkItems.FindWorkItem(ctx, ref)
	return workids.Ref{QualifiedID: item.QualifiedID, WorkID: item.ID}, found, err
}

// subjectRefs are the ids a wait's subject is known by.
func subjectRefs(w store.AgentWait) []string {
	return []string{deref(w.SubjectRef), deref(w.SubjectID), deref(w.SubjectQualifiedID)}
}
