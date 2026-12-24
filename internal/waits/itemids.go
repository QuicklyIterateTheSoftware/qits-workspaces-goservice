package waits

import (
	"context"
	"errors"
	"maps"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// An event about a work item names it by its UUID in entityId, by its qualified id there, or by
// qualifiedId alone; a wait's selection names it at entityId by either (qits-4935). The selections stay
// as they were declared, and the event is read in each of the ways it could have been written. Both
// ids are of the same item, so no selection takes another one's event for it.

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
	technical, err := s.withItemIDs(ctx, obj, true)
	if err != nil {
		return asIs, err
	}
	readable, _ := s.withItemIDs(ctx, obj, false)
	return itemEvent{technical: technical, views: []any{tree, technical, readable}}, nil
}

// withItemIDs is the payload with the UUIDs of its items in their id fields, or their qualified ids.
func (s *Service) withItemIDs(ctx context.Context, obj map[string]any, technical bool) (map[string]any, error) {
	out, err := s.oneWithItemIDs(ctx, obj, technical)
	if err != nil {
		return nil, err
	}
	if entities, ok := obj["entities"].([]any); ok {
		all := make([]any, len(entities))
		for i, e := range entities {
			all[i] = e
			if eo, ok := e.(map[string]any); ok {
				if all[i], err = s.oneWithItemIDs(ctx, eo, technical); err != nil {
					return nil, err
				}
			}
		}
		out["entities"] = all
	}
	return out, nil
}

func (s *Service) oneWithItemIDs(ctx context.Context, obj map[string]any, technical bool) (map[string]any, error) {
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
			out[f[0]] = found
		}
	}
	return out, nil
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

func (s *Service) lookUpWork(ctx context.Context, ref string) (string, bool, error) {
	if s.WorkItems == nil {
		return "", false, errors.New("qits-projects is not configured")
	}
	item, found, err := s.WorkItems.FindWorkItem(ctx, ref)
	return item.ID, found, err
}

// subjectRefs are the ids a wait's subject is known by.
func subjectRefs(w store.AgentWait) []string {
	return []string{deref(w.SubjectRef), deref(w.SubjectID), deref(w.SubjectQualifiedID)}
}
