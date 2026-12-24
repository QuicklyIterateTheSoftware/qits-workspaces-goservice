package branches

import (
	"context"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
)

// The operations of docs/openapi.yml this package serves, each with the refusals it may answer.

// CleanupBranch answers POST /workspaces/api/branches/cleanup.
func (a API) CleanupBranch(ctx context.Context, call apigen.CleanupBranchCall) (apigen.CleanupBranchAnswer, error) {
	return calls.Refusals[apigen.CleanupBranchAnswer]{400: apigen.CleanupBranch400, 403: apigen.CleanupBranch403, 404: apigen.CleanupBranch404, 409: apigen.CleanupBranch409, 413: apigen.CleanupBranch413, 500: apigen.CleanupBranch500, 503: apigen.CleanupBranch503}.Of(a.cleanupBranch(ctx, call))
}

// MergeBranch answers POST /workspaces/api/branches/merge.
func (a API) MergeBranch(ctx context.Context, call apigen.MergeBranchCall) (apigen.MergeBranchAnswer, error) {
	return calls.Refusals[apigen.MergeBranchAnswer]{400: apigen.MergeBranch400, 403: apigen.MergeBranch403, 404: apigen.MergeBranch404, 409: apigen.MergeBranch409, 413: apigen.MergeBranch413, 500: apigen.MergeBranch500, 503: apigen.MergeBranch503}.Of(a.mergeBranch(ctx, call))
}

// ResolveReleasedBranch answers POST /workspaces/api/branches/resolution.
func (a API) ResolveReleasedBranch(ctx context.Context, call apigen.ResolveReleasedBranchCall) (apigen.ResolveReleasedBranchAnswer, error) {
	return calls.Refusals[apigen.ResolveReleasedBranchAnswer]{400: apigen.ResolveReleasedBranch400, 403: apigen.ResolveReleasedBranch403, 404: apigen.ResolveReleasedBranch404, 409: apigen.ResolveReleasedBranch409, 413: apigen.ResolveReleasedBranch413, 500: apigen.ResolveReleasedBranch500, 503: apigen.ResolveReleasedBranch503}.Of(a.resolveReleasedBranch(ctx, call))
}

// SweepBranches answers POST /workspaces/api/gc/branches.
func (a API) SweepBranches(ctx context.Context, call apigen.SweepBranchesCall) (apigen.SweepBranchesAnswer, error) {
	return calls.Refusals[apigen.SweepBranchesAnswer]{400: apigen.SweepBranches400, 403: apigen.SweepBranches403, 413: apigen.SweepBranches413}.Of(a.sweepBranches(ctx, call))
}
