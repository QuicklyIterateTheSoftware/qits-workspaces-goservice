package contracts_test

import (
	"context"
	"fmt"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	releasegoldenmasters "qits.wohlben.eu/qits-release-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// releasePact is a wait's reads of qits-release (qits-3398): the release request, the branch
// deliveries and the CI step run it waits on, built from its golden masters
// (qits.<domain>/qits-release-golden-masters). qits-projects served the first two until its Go
// service left them to qits-release; qits-ci served CI runs until it was retired (qits-4063).
//
// Not consumed: a request's detail, a delivery's runId and a step run's startedAt and
// finishedAt. All are null in the recordings, which the Go kit cannot bind yet; the client reads
// them as optional.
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
		// A step run waiting for its lease: its queuedAt is when its state began, and its
		// expectedSeconds when it should end.
		contracts.GoldenRow{Trigger: waitCreated, State: "a project with steps running, next and waiting",
			OperationID: "getProjectReleaseStep", Client: waitsProjects,
			Consumes: []string{"step.id", "step.state", "step.queuedAt", "step.expectedSeconds"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ReleaseURL: base, OverdueFactor: 2}).Resolve(ctx, waits.KindCIRun,
					op.Params["stepRunId"], op.Params["projectId"])
				if err == nil && (r == nil || r.SubjectID != op.Params["stepRunId"] || r.State == "" || r.StateAt == nil ||
					r.ExpectedBy == nil) {
					err = fmt.Errorf("the step run resolves to %+v", r)
				}
				return err
			}},
	)
}
