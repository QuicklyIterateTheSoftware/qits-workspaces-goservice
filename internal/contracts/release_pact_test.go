package contracts_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	releasegoldenmasters "qits.wohlben.eu/qits-release-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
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
	release := contracts.MustReadGoldenMasters(t, anyOwner{releasegoldenmasters.FS}, "qits-release-service")
	waitCreated := contracts.OnOperation("createAgentWait")
	const state = "a folded release request with two branches"
	missing := func(operation, kind string, ref func(contracts.Operation) string) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: waitCreated, State: "no release request with the given id", OperationID: operation,
			Client: waitsProjects, Consumes: []string{"code", "message"}, Exact: []string{"code"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				return noSubject((&waits.HTTPResolver{ReleaseURL: base}).Resolve(ctx, kind, ref(op)))
			}}
	}
	return release.Pact(t, "qits-workspaces-goservice", nil,
		contracts.GoldenRow{Trigger: waitCreated, State: "a release request named by its readable ids", OperationID: "getReleaseRequest",
			// The qualified id is enough: no project in the query.
			Query: map[string]string{}, Client: waitsProjects, Consumes: []string{"request.qualifiedId", "request.projectSlug", "request.state", "request.updatedAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ReleaseURL: base}).Resolve(ctx, apigen.WaitSubjectKindReleaseRequest.String(), op.Params["requestId"])
				if err == nil && (r == nil || r.SubjectQualifiedID != op.Params["requestId"] || r.ProjectSlug == "" || r.State == "" || r.StateAt == nil) {
					err = fmt.Errorf("the release request resolves to %+v", r)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: waitCreated, State: state, OperationID: "getBranchDeliveries",
			// The branch alone, in every project.
			Client:   waitsProjects,
			Consumes: []string{"everywhere", "deliveries[].repository", "deliveries[].projectSlug", "deliveries[].step", "deliveries[].qualifiedId", "deliveries[].changedAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ReleaseURL: base}).Resolve(ctx, apigen.WaitSubjectKindBranch.String(), op.Params["branch"])
				if err == nil && (r == nil || r.Branch == nil || r.Branch.Everywhere == "" || len(r.Branch.Deliveries) == 0 || r.Branch.Deliveries[0].ProjectSlug == "") {
					err = fmt.Errorf("the branch resolves to %+v", r)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: waitCreated, State: state, OperationID: "getBranchDeliveries", Variant: "in one project",
			// A wait on one project's deliveries (qits-5168) reads that project's everywhere.
			Query: map[string]string{"branch": "ticket/qits-12", "project": "contract"}, Client: waitsProjects,
			Consumes: []string{"everywhere", "deliveries[].repository", "deliveries[].step", "deliveries[].qualifiedId", "deliveries[].changedAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ReleaseURL: base}).ResolveBranch(ctx, op.Params["branch"], "contract")
				if err == nil && (r == nil || r.Branch == nil || r.Branch.Everywhere == "" || len(r.Branch.Deliveries) == 0) {
					err = fmt.Errorf("the branch resolves to %+v", r)
				}
				return err
			}},
		// A step run waiting for its lease: its queuedAt is when its state began, and its
		// expectedSeconds when it should end.
		contracts.GoldenRow{Trigger: waitCreated, State: "a project with steps running, next and waiting",
			OperationID: "getProjectReleaseStep", Client: waitsProjects,
			Consumes: []string{"step.id", "step.projectSlug", "step.state", "step.queuedAt", "step.expectedSeconds"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, err := (&waits.HTTPResolver{ReleaseURL: base, OverdueFactor: 2}).Resolve(ctx, apigen.WaitSubjectKindCiRun.String(), op.Params["stepRunId"])
				if err == nil && (r == nil || r.SubjectID != op.Params["stepRunId"] || r.ProjectSlug == "" || r.State == "" || r.StateAt == nil ||
					r.ExpectedBy == nil) {
					err = fmt.Errorf("the step run resolves to %+v", r)
				}
				return err
			}},
		// A subject that is not there, known by its code (qits-4385).
		missing("getReleaseRequest", apigen.WaitSubjectKindReleaseRequest.String(), func(op contracts.Operation) string { return op.Params["requestId"] }),
		missing("getProjectReleaseStep", apigen.WaitSubjectKindCiRun.String(), func(op contracts.Operation) string { return path.Base(op.Path) }),
	)
}

// anyOwner is the golden masters with the path a wait asks: "-" in place of the repository and the
// project, which the recordings name. The kit holds the sent path to the recorded one.
type anyOwner struct{ fs.FS }

var ownerless = strings.NewReplacer(
	"/repositories/{repoId}/release-requests/{requestId}\"", "/repositories/-/release-requests/{requestId}\"",
	"/projects/{projectId}/steps/", "/projects/-/steps/")

func (f anyOwner) ReadFile(name string) ([]byte, error) {
	raw, err := fs.ReadFile(f.FS, name)
	return []byte(ownerless.Replace(string(raw))), err
}

// noSubject holds a wait's look-up to the answer that ends the wait: the subject is not there.
func noSubject(r *waits.Resolved, err error) error {
	if !errors.Is(err, waits.ErrNotFound) {
		return fmt.Errorf("the missing subject resolves to %+v, %v", r, err)
	}
	return nil
}
