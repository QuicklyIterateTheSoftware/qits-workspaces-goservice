package contracts_test

import (
	"context"
	"fmt"
	"testing"

	githostgoldenmasters "qits.wohlben.eu/qits-githost-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// The client sites of the calls to the githost's repository rows, as the call guard names them.
const (
	repositoryFind = "internal/lifecycle.RepositoryClient.Find"
	repositoryList = "internal/lifecycle.RepositoryClient.List"
)

// githostPact is this service's reads of the repository rows at the githost (qits-3839), built
// from its golden masters (qits.<domain>/qits-githost-golden-masters). qits-projects served them
// until its Go service left them to the githost (epic qits-3368).
func githostPact(t *testing.T) contracts.ConsumerPact {
	githost := contracts.MustReadGoldenMasters(t, githostgoldenmasters.FS, "qits-githost-goservice")
	repository := []string{"repository.id", "repository.name", "repository.projectSlug", "repository.mainBranch"}
	// The project's UUID is qits-projects', by the slug (projectsPact, "the UUID for a token and a lease"): FindWithProject
	// asks the git host the same.
	client := func(base string) *lifecycle.RepositoryClient { return &lifecycle.RepositoryClient{URL: base} }
	find := func(trigger contracts.Trigger) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: "a project with repository rows", OperationID: "getRepositoryRecord",
			Client: repositoryFind, Consumes: repository,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, ok, err := client(base).Find(ctx, op.Params["repositoryId"])
				switch {
				case err != nil:
					return err
				case !ok || r.ID != op.Params["repositoryId"] || r.Name == "" || r.ProjectSlug == "" || r.MainBranch == "":
					return fmt.Errorf("the repository reads %+v (found %v)", r, ok)
				}
				return nil
			}}
	}
	// The same by <project>/<name>, which a request may name a repository by (qits-4935).
	findByName := func(trigger contracts.Trigger) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: "a project with repository rows", OperationID: "resolveRepositoryRecordName",
			Client: repositoryFind, Consumes: repository,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, ok, err := client(base).Find(ctx, op.Params["projectSlug"]+"/"+op.Params["repoName"])
				switch {
				case err != nil:
					return err
				case !ok || r.ID == "" || r.Name != op.Params["repoName"] || r.ProjectSlug == "" || r.MainBranch == "":
					return fmt.Errorf("the repository reads %+v (found %v)", r, ok)
				}
				return nil
			}}
	}
	return githost.Pact(t, "qits-workspaces-goservice", nil,
		// A repository that is gone: only this code says it (qits-4915).
		contracts.GoldenRow{Trigger: contracts.OnOperation("listAgentDispatchReferences"), State: "no repository with the given id",
			OperationID: "getRepositoryRecord", Variant: "gone", Client: repositoryFind,
			Consumes: []string{"error"}, Exact: []string{"error"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				r, found, err := client(base).Find(ctx, op.Params["repositoryId"])
				if err == nil && (found || !r.Gone) {
					err = fmt.Errorf("the repository does not read as gone: %+v (found %v)", r, found)
				}
				return err
			}},
		// The lifecycle's repository lookup.
		find(contracts.OnOperation("createAgent")),
		find(contracts.OnOperation("dispatchAgent")),
		findByName(contracts.OnOperation("createAgent")),
		findByName(contracts.OnOperation("dispatchAgent")),
		findByName(contracts.OnOperation("putProjectAgents")),
		find(contracts.OnOperation("sweepBranches")),
		findByName(contracts.OnOperation("sweepBranches")),
		find(contracts.OnOperation("captureWork")),
		find(contracts.OnEvent("workspace-daemon:agent-branch-pushed")),
		// A project's repositories, the wrapper among them (agents.ProjectsClient.Repositories).
		contracts.GoldenRow{Trigger: contracts.OnEvent("workspace-daemon:agent-branch-pushed"), State: "a project with a wrapper repository, asked for by its slug",
			OperationID: "listProjectRepositoryRecords", Client: repositoryList,
			Consumes: []string{"entries[].repository.id", "entries[].repository.name",
				"entries[].repository.projectSlug", "entries[].repository.mainBranch"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				list, err := (&agents.ProjectsClient{GithostURL: base}).Repositories(ctx, op.Params["projectSlug"])
				if err == nil && (len(list) == 0 || list[0].ID == "" || list[0].Name == "" || list[0].ProjectSlug == "") {
					err = fmt.Errorf("the repositories read %+v", list)
				}
				return err
			}},
	)
}
