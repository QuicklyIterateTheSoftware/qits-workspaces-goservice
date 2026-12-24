package agentapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// A body names its repository by projectSlug and repositoryName or by the deprecated repositoryId, which
// decides when both are said; a name alone could be another project's (qits-4935).
func TestABodyNamesItsRepositoryByEitherForm(t *testing.T) {
	const byID, byName = `"repositoryId":"` + wrapperRepo + `"`, `"projectSlug":"qits","repositoryName":"wrapper"`
	forms := []struct {
		name, repository string
		code             int
		want             string
	}{
		{"the id", byID, 200, ""},
		{"the name", byName, 200, ""},
		{"the name with spaces and capitals of the slug", `"projectSlug":" Qits ","repositoryName":" wrapper "`, 200, ""},
		{"both", byID + "," + byName, 200, ""},
		{"both, and the name is another's", byID + `,"projectSlug":"other","repositoryName":"ledger"`, 200, ""},
		{"the id with a blank name", byID + `,"projectSlug":"","repositoryName":""`, 200, ""},
		{"another repository's name", `"projectSlug":"other","repositoryName":"ledger"`, 409, agents.CodeOtherRepository},
		{"the name in another project", `"projectSlug":"other","repositoryName":"wrapper"`, 404, "Repository not found: other/wrapper"},
		{"a name without its project", `"repositoryName":"wrapper"`, 400, "projectSlug must not be blank"},
		{"neither", `"projectSlug":"qits"`, 400, "repositoryId must not be blank"},
	}
	for path, more := range map[string]string{
		"/workspaces/api/agent-dispatches": `,"wrapperBranch":"ticket/qits-7","workId":"` + bugTicket.id + `"}`,
		"/workspaces/api/agents":           `,"workId":"` + bugTicket.id + `","entityId":"` + bugTicket.qualified + `","kind":"TICKET"}`,
	} {
		t.Run(path, func(t *testing.T) {
			s := start(t)
			s.named()
			s.items.byID[bugTicket.id] = agents.WorkItem{ID: bugTicket.id, QualifiedID: bugTicket.qualified, ProjectID: projectID}
			slot := s.slot(wrapperRepo, "ws-contract", apigen.WorkspaceRuntimeStatusQueued.String(), false)
			s.byState(agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
			for _, f := range forms {
				code, body := s.do(http.MethodPost, path, s.bearer, []byte("{"+f.repository+more))
				if code != f.code || !strings.Contains(string(body), f.want) {
					t.Errorf("%s: %d %s", f.name, code, body)
				}
			}
			var n int
			if err := s.db.QueryRow(t.Context(), "select count(*) from agent_worktree").Scan(&n); err != nil || n != 1 {
				t.Errorf("%d agents, %v", n, err)
			}
			// The desk is held to its project by the name as by the id.
			for _, f := range forms[:2] {
				code, body := s.do(http.MethodPost, path, s.desk(otherProjectID), []byte("{"+f.repository+more))
				expect(t, "another project's desk by "+f.name, code, body, http.StatusForbidden, ownProjectRefusal)
			}
		})
	}
}

// named gives the wrapper and the other project's repository the names of a githost that sends slugs.
func (s *server) named() {
	s.repos.Byid[wrapperRepo] = lifecycle.RepositoryWithProject{ID: wrapperRepo, Name: "wrapper", ProjectID: projectID, ProjectSlug: "qits", MainBranch: "main"}
	s.repos.Byid[otherRepo] = lifecycle.RepositoryWithProject{ID: otherRepo, Name: "ledger", ProjectID: otherProjectID, ProjectSlug: "other", MainBranch: "main"}
}

// The statement of a project's agents takes the wrapper either way, and says the same agents after both.
func TestAStatementNamesItsRepositoryByEitherForm(t *testing.T) {
	s := start(t)
	s.named()
	put := func(repository string) (int, []byte) {
		return s.do(http.MethodPut, "/workspaces/api/projects/"+projectID+"/agents", s.idp.Mint(t, "qits:system"), []byte(`{"projectSlug":"qits"`+repository+
			`,"agents":[{"name":"desk","surface":"project.desk","description":"d","state":"STOPPED","token":{"kind":"desk-session","context":"`+projectID+`"}}]}`))
	}
	ids := func(body []byte) string {
		var out []struct{ AgentID, RepositoryID string }
		if err := json.Unmarshal(body, &out); err != nil || len(out) != 1 {
			t.Fatalf("%s: %v", body, err)
		}
		return out[0].AgentID + " " + out[0].RepositoryID
	}
	var first string
	for i, repository := range []string{`,"repositoryId":"` + wrapperRepo + `"`, `,"repositoryName":"wrapper"`, `,"repositoryId":"` + wrapperRepo + `","repositoryName":"ledger"`} {
		code, body := put(repository)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", repository, code, body)
		}
		if i == 0 {
			first = ids(body)
		} else if ids(body) != first {
			t.Errorf("%s: %s, first %s", repository, ids(body), first)
		}
	}
	code, body := put("")
	if code != http.StatusBadRequest {
		t.Errorf("no repository: %d %s", code, body)
	}
}
