package branches

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
)

// Limits on a sweep request, so one request cannot hold the service for long.
const (
	maxSweepRepositories = 1000
	maxKeepPrefixes      = 100
)

// API is the operations of the branches: those of the Java BranchController,
// BranchResolutionController and GcController.
type API struct{ Service *Service }

const notThisJSON = "The request body is not valid JSON for this request."

var bodies = calls.Bodies{Invalid: calls.Saying(notThisJSON)}

func refuse(message string) error { return calls.Refuse(http.StatusBadRequest, message) }

// person is the BranchController's own refusal in the method body, as Java
// keeps it beside the class's roles. It admits a person, an admin agent, and
// qits:system too (owner ruling, qits-3092).
func person(ctx context.Context, route string) error {
	if desk.HasAnyRole(ctx, auth.RoleAdmin, "qits:admin-agent", auth.RoleSystem) {
		return nil
	}
	return calls.Refuse(http.StatusForbidden, route+" takes qits:admin or qits:admin-agent, and this token has neither")
}

func (a API) mergeBranch(ctx context.Context, call apigen.MergeBranchCall) (none apigen.MergeBranchAnswer, _ error) {
	if err := person(ctx, "/branches/merge"); err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	res, err := a.Service.Merge(ctx, call.RepositoryID(), b.Source, b.Target, b.Result)
	return apigen.MergeBranch200(res), a.logged(ctx, err)
}

func (a API) cleanupBranch(ctx context.Context, call apigen.CleanupBranchCall) (none apigen.CleanupBranchAnswer, _ error) {
	if err := person(ctx, "/branches/cleanup"); err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	if b.Branch == "" {
		return none, refuse("A branch is required.")
	}
	err = a.Service.Cleanup(ctx, call.RepositoryID(), b.Branch)
	return apigen.CleanupBranch200(apigen.Response6{Success: true}), a.logged(ctx, err)
}

func (a API) resolveReleasedBranch(ctx context.Context, call apigen.ResolveReleasedBranchCall) (none apigen.ResolveReleasedBranchAnswer, _ error) {
	repoID := call.RepositoryID()
	// DeskBinding.requireRepository, closed: a bound desk acts only on a
	// repository the registry knows in its own project. Java lets an unknown
	// repository through; here it is 403 too.
	if !desk.MayUse(ctx, a.Service.Repositories, repoID) {
		return none, calls.Refuse(http.StatusForbidden, desk.OwnProject)
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	if len(b.Branch) > MaxName || len(repoID) > MaxName || len(b.Target) > MaxName || len(b.Commit) > MaxName {
		return none, refuse("A branch, repository id, version or commit is too long.")
	}
	res, err := a.Service.Resolve(ctx, repoID, b.Branch, b.Target, b.Commit)
	return apigen.ResolveReleasedBranch200(res), a.logged(ctx, err)
}

// deskRows is the sweep's repositories as a bound desk may name them: each
// one in its own project, with its name and main branch read from the
// registry, never from the request. Any other repository is 403, the dry run
// too: a dry run discloses the branches.
func (a API) deskRows(ctx context.Context, rows []SweepRepository) ([]SweepRepository, error) {
	refused := calls.Refuse(http.StatusForbidden, desk.OwnProject)
	out := make([]SweepRepository, 0, len(rows))
	for _, row := range rows {
		if row.ID != "" && !ValidRepositoryID(row.ID) || sweepKey(row) == "" {
			return nil, refused
		}
		repo, found, err := a.Service.Repositories.Find(ctx, sweepKey(row))
		if err != nil || !found || !desk.InProject(ctx, repo.ProjectSlug) {
			return nil, refused
		}
		out = append(out, SweepRepository{ID: cmp.Or(row.ID, repo.ID), Name: repo.Name, MainBranch: repo.MainBranch})
	}
	return out, nil
}

func (a API) sweepBranches(ctx context.Context, call apigen.SweepBranchesCall) (none apigen.SweepBranchesAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	var dryRun *bool
	if b.DryRun != nil && json.Unmarshal(b.DryRun, &dryRun) != nil {
		return none, refuse(notThisJSON)
	}
	if (dryRun == nil || !*dryRun) && desk.Bound(ctx) {
		return none, calls.Refuse(http.StatusForbidden, "The delivery desk may only dry-run the branch sweep: deleting a branch is a push.")
	}
	if dryRun == nil {
		// Never a guess: a sweep deletes, and a caller that meant one would not see a silent dry run (qits-4381).
		return none, refuse("dryRun is required: true only reports the merged branches, false deletes them.")
	}
	if b.Repositories == nil {
		return none, refuse("repositories is required.")
	}
	if len(b.Repositories) > maxSweepRepositories || len(b.KeepPrefixes) > maxKeepPrefixes {
		return none, refuse("Too many repositories or kept prefixes in one sweep.")
	}
	for _, repo := range b.Repositories {
		if repo.ID != "" && !ValidRepositoryID(repo.ID) || len(repo.Name) > MaxName || len(repo.ProjectSlug) > MaxName || len(repo.MainBranch) > MaxName {
			return none, refuse("A repository of the sweep is not valid: " + echo(repo.ID))
		}
	}
	rows := b.Repositories
	if desk.Bound(ctx) {
		if rows, err = a.deskRows(ctx, rows); err != nil {
			return none, err
		}
	}
	return apigen.SweepBranches200(a.Service.Sweep(ctx, rows, b.KeepPrefixes, *dryRun)), nil
}

// logged is err. A refusal that is a 500 says what failed, and is logged here;
// at debug when the caller left, as nothing is wrong here then (qits-4800).
func (a API) logged(ctx context.Context, err error) error {
	if ref, ok := AsRefusal(err); ok && ref.Status >= http.StatusInternalServerError {
		level := slog.LevelError
		if errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Canceled) {
			level = slog.LevelDebug
		}
		a.Service.log().Log(ctx, level, "a branch request failed", "error", err)
	}
	return err
}
