package contracts_test

import (
	"context"
	"fmt"
	"testing"

	cigoldenmasters "qits.wohlben.eu/qits-ci-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// ciPact is a wait's read of its CI run at qits-ci (qits-3346, Java pact row "createAgentWait:
// getRun"), built from its golden masters (qits.<domain>/qits-ci-golden-masters, qits-3348). The
// recorded finished run, as it holds every field the resolver reads, the step predictions too.
func ciPact(t *testing.T) contracts.ConsumerPact {
	ci := contracts.MustReadGoldenMasters(t, cigoldenmasters.FS, "qits-ci-service")
	return ci.Pact(t, "qits-workspaces-goservice", nil, contracts.GoldenRow{
		Trigger: contracts.OnOperation("createAgentWait"), State: "a finished run of the project", OperationID: "getRun",
		Client:   "internal/waits.getRun",
		Consumes: []string{"id", "status", "createdAt", "startedAt", "finishedAt", "expectedStepDurationsMillis"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			r, err := (&waits.HTTPResolver{CIURL: base}).Resolve(ctx, waits.KindCIRun, op.Params["runId"], "")
			if err == nil && (r == nil || r.SubjectID != op.Params["runId"] || r.State == "" || r.StateAt == nil || r.ExpectedBy == nil) {
				err = fmt.Errorf("the run resolves to %+v", r)
			}
			return err
		},
	})
}
