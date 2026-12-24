package waits

import (
	"context"
	"slices"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A repository that is renamed while a wait on it is open (qits-4928). qits-release's events and rows name
// it by its new name from then on (qits-5157), so the new name is written into the wait's conditions. Only
// a group that names the repository's project, or its id, beside the old name is changed: a name alone may
// be another project's repository's. A wait on the name alone finds no delivery any more and breaks with
// that reason, or times out.

// RepositoryRenamed is the git host's event, also of an archived repository.
const RepositoryRenamed = "RepositoryRenamed"

// followRename renames the repository in the OPEN branch waits that were declared before the rename; a
// later one that has the old name means the repository that has it now.
func (s *Service) followRename(ctx context.Context, obj map[string]any, occurredAt *time.Time) error {
	project, _ := text(obj, "projectId") // the project's slug
	id, _ := text(obj, "repositoryId")
	from, _ := text(obj, "oldName")
	to, _ := text(obj, "newName")
	if javaBlank(from) || javaBlank(to) || from == to {
		return nil
	}
	renamedAt := occurredAt
	if at, _ := text(obj, "renamedAt"); at != "" {
		if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
			renamedAt = &t
		}
	}
	return s.tx(ctx, func(q *store.Queries) error {
		open, err := q.LockOpenWaitsByEvent(ctx, BranchDeliveryChanged)
		if err != nil {
			return err
		}
		for _, w := range open {
			sel, _ := storedSelection(w.Selection)
			if sel == nil || occurredBefore(renamedAt, w.CreatedAt) || !renameIn(sel, project, id, from, to) {
				continue
			}
			if err := q.SetWaitSelection(ctx, store.SetWaitSelectionParams{ID: w.ID, Selection: sel.JSON()}); err != nil {
				return err
			}
			if err := q.AccountWaitDeliveryRenamed(ctx, store.AccountWaitDeliveryRenamedParams{WaitID: w.ID, OldName: from, NewName: to}); err != nil {
				return err
			}
			s.log().Info("a wait follows its renamed repository", "holder", holderOf(w), "label", w.Label, "wait", w.ID, "from", from, "to", to)
		}
		return nil
	})
}

// renameIn writes the new name into the groups of sel that name the repository; false when none does.
func renameIn(sel *selection.Selection, project, id, from, to string) bool {
	changed := false
	for _, g := range sel.When {
		names := func(path, value string) bool {
			return value != "" && slices.Contains(g, selection.Condition{Path: path, Op: selection.Exact, Value: value})
		}
		if !names(pathProjectSlug, project) && !names(pathRepoID, id) {
			continue
		}
		for i := range g {
			if g[i].Path == pathRepo && g[i].Op == selection.Exact && g[i].Value == from {
				g[i].Value, changed = to, true
			}
		}
	}
	return changed
}
