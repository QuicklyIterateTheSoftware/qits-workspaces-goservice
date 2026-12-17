package contracts_test

import (
	"context"
	"fmt"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	releasegoldenmasters "qits.wohlben.eu/qits-release-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// releasePact is a wait's reads of qits-release (qits-3398): the release request and the
// branch deliveries it waits on, built from its golden masters
// (qits.<domain>/qits-release-golden-masters). qits-projects served them until its Go service
// left them to qits-release.
//
// Not consumed: a request's detail and a delivery's runId. Both are null in the recordings,
// which the Go kit cannot bind yet; the client reads both as optional.
func releasePact(t *testing.T) contracts.ConsumerPact {
	release := contracts.MustReadGoldenMasters(t, releasegoldenmasters.FS, "qits-release-service")
	waitCreated := contracts.OnOperation("createAgentWait")
	const state = "a folded release request with two branches"
	return release.Pact(t, "qits-workspaces-goservice", nil,
		contracts.GoldenRow{Trigger: waitCreated, State: state, OperationID: "getProjectReleaseRequest",
			Client: waitsProjects, Consumes: []string{"request.id", "request.qualifiedId", "request.state", "request.updatedAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ReleaseURL: base}).Resolve(ctx, waits.KindReleaseRequest, op.Params["qualifiedId"], op.Params["projectId"])
				if err == nil && (r == nil || r.SubjectID != op.Params["requestId"] || r.State == "" || r.StateAt == nil) {
					err = fmt.Errorf("the release request resolves to %+v", r)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: waitCreated, State: state, OperationID: "getBranchDeliveries",
			// The branch alone: the resolver leaves project out when it has none.
			Client:   waitsProjects,
			Consumes: []string{"everywhere", "deliveries[].repository", "deliveries[].step", "deliveries[].qualifiedId", "deliveries[].changedAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ReleaseURL: base}).Resolve(ctx, waits.KindBranch, op.Params["branch"], "")
				if err == nil && (r == nil || r.Branch == nil || r.Branch.Everywhere == "" || len(r.Branch.Deliveries) == 0) {
					err = fmt.Errorf("the branch resolves to %+v", r)
				}
				return err
			}},
	)
}
