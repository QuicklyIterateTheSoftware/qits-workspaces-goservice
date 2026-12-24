package waits

import (
	"context"
	"errors"
	"slices"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

// Which row of a branch's lookup is of the repository a wait names. The wait of a join names it as the
// rows do, by its name and its project's slug (qits-4928). A wait stored before that, one whose event had
// no slug and one declared so by hand name its id, which only BranchDeliveryChanged has: with it no other repository's event matches, whatever is renamed. The
// git host says what the repository is called now, and the row that is called so is its row. A row that
// may be another's is nobody's: the wait then waits for its event.

// repositoryIDs are the ids a selection's groups name their repository by, exactly.
func repositoryIDs(sel *selection.Selection) []string { return exactValues(sel, pathRepoID) }

// exactValues are the values a selection's groups name at path, exactly.
func exactValues(sel *selection.Selection, path string) []string {
	var values []string
	if sel == nil {
		return nil
	}
	for _, g := range sel.When {
		for _, c := range g {
			if c.Path == path && c.Op == selection.Exact && c.Value != "" && !slices.Contains(values, c.Value) {
				values = append(values, c.Value)
			}
		}
	}
	return values
}

// knowRepositories is found with the rows of the repositories sel names by id known as theirs. The error
// is a sentence for subject_error.
func (s *Service) knowRepositories(ctx context.Context, sel *selection.Selection, found *Resolved) (*Resolved, error) {
	ids := repositoryIDs(sel)
	if found == nil || found.Branch == nil || len(found.Branch.Deliveries) == 0 || len(ids) == 0 {
		return found, nil
	}
	rows := slices.Clone(found.Branch.Deliveries)
	for _, id := range ids {
		// The answer names a repository that had no name by its id.
		if i := slices.IndexFunc(rows, func(d Delivery) bool { return d.Repository == id }); i >= 0 {
			rows[i].repoID = id
			continue
		}
		if s.Repositories == nil {
			continue
		}
		repo, ok, err := s.Repositories.Find(ctx, id)
		if err != nil {
			s.log().Warn("a wait's repository could not be read", "repository", id, "error", err)
			return nil, errors.New("The repository " + id + " could not be read from qits-githost.")
		}
		if !ok || repo.ID != id || repo.Name == "" || repo.ProjectSlug == "" {
			continue
		}
		called := func(d Delivery) bool { return d.Repository == repo.Name && d.ProjectSlug == repo.ProjectSlug }
		i := slices.IndexFunc(rows, called)
		// Two rows of one name: one is of a repository that was called so before.
		if i < 0 || slices.ContainsFunc(rows[i+1:], called) {
			continue
		}
		rows[i].repoID = id
	}
	known := *found
	known.Branch = &Branch{Everywhere: found.Branch.Everywhere, Deliveries: rows}
	return &known, nil
}

// mayBeOf tells whether a row may be of a repository the selection waits on: any, unless every group names
// its repository by another id or project. What the row does not say is not taken for the same.
func mayBeOf(sel *selection.Selection, d Delivery) bool {
	if sel == nil {
		return true
	}
	for _, g := range sel.When {
		one := &selection.Selection{Event: sel.Event, When: [][]selection.Condition{g}}
		ids, projects := repositoryIDs(one), exactValues(one, pathProjectSlug)
		if (len(ids) == 0 || slices.Contains(ids, d.repoID)) && (len(projects) == 0 || slices.Contains(projects, d.ProjectSlug)) {
			return true
		}
	}
	return len(sel.When) == 0
}
