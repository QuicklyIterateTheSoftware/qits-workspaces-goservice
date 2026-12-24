package branches_test

import (
	"slices"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// named makes the githost answer with slugs.
func (f *fixture) named() {
	f.repos.Byid[repoID] = lifecycle.RepositoryWithProject{ID: repoID, Name: "invoices", ProjectID: projectID, ProjectSlug: "qits", MainBranch: "master"}
}

// The sweep takes a repository by project and name, and an agent keeps its branch whatever its row names
// the repository by (qits-4935).
func TestTheSweepTakesARepositoryByName(t *testing.T) {
	byName := map[string]any{"projectSlug": "qits", "name": "invoices"}
	byID := map[string]any{"id": repoID, "name": "invoices", "mainBranch": "master"}
	for row, sql := range map[string]string{
		"a row without a name": `update agent_worktree set repository_project = null, repository_name = null`,
		"a row with both":      `update agent_worktree set repository_project = 'qits', repository_name = 'invoices'`,
		"a row without a UUID": `update agent_worktree set repository_id = null, repository_project = 'qits', repository_name = 'invoices'`,
	} {
		t.Run(row, func(t *testing.T) {
			f := sweepOrigin(t)
			f.named()
			f.agent(t, "merged-work", apigen.AgentStateActive.String(), "IN_PROGRESS")
			if _, err := f.pool.Exec(t.Context(), sql); err != nil {
				t.Fatal(err)
			}
			for _, repository := range []map[string]any{byName, byID} {
				code, body := f.sweep(t, f.admin, false, nil, repository)
				if code != 200 || len(body["errors"].([]any)) != 0 || slices.Contains(removed(body), "merged-work") || !f.has(t, "merged-work") {
					t.Fatalf("%v: %d %v", repository, code, body)
				}
			}
		})
	}
	f := sweepOrigin(t)
	f.named()
	_, body := f.sweep(t, f.admin, false, nil, map[string]any{"projectSlug": "qits", "name": "gone"}, map[string]any{"projectSlug": "other", "name": "invoices"})
	if errs := body["errors"].([]any); len(errs) != 2 || len(removed(body)) != 0 {
		t.Fatalf("unknown names: %v", body)
	}
	if _, body = f.sweep(t, f.admin, false, nil, byName); !slices.Contains(removed(body), "merged-work") {
		t.Fatalf("by name: %v", body)
	}
}

// While the githost cannot say which repository is meant, no branch is deleted: a row may name it by the
// other form.
func TestASweepThatCannotAskDeletesNothing(t *testing.T) {
	f := sweepOrigin(t)
	f.repos.Down = true
	_, body := f.sweep(t, f.admin, false, nil)
	if errs := body["errors"].([]any); len(errs) != 1 || len(removed(body)) != 0 || !f.has(t, "merged-work") {
		t.Fatalf("%v", body)
	}
}

// A release reaches the agent of its branch whatever its row names the repository by.
func TestAReleaseFindsTheAgentInEveryForm(t *testing.T) {
	for row, sql := range map[string]string{
		"a row without a name": `update agent_worktree set repository_project = null, repository_name = null`,
		"a row without a UUID": `update agent_worktree set repository_id = null, work_id = null, work_qualified_id = 'contract-00000001-9', repository_project = 'qits', repository_name = 'invoices'`,
	} {
		t.Run(row, func(t *testing.T) {
			f := start(t)
			f.named()
			id := f.agent(t, "ticket/contract-00000001-9", apigen.AgentStateActive.String(), "VERIFIED")
			if _, err := f.pool.Exec(t.Context(), sql); err != nil {
				t.Fatal(err)
			}
			code, body := f.resolve(t, f.admin, "ticket/contract-00000001-9")
			if ids, _ := body["agentIds"].([]any); code != 200 || len(ids) != 1 || ids[0] != id.String() {
				t.Fatalf("%d %v", code, body)
			}
		})
	}
}
