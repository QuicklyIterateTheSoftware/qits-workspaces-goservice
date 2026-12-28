package agentapi_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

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

// A state or a token kind that is none, a text or not, is wrong with its agent alone (qits-5404).
func TestAnUnknownStateOrKindSkipsItsAgentAlone(t *testing.T) {
	s := start(t)
	s.named()
	put := func(state, kind string) string {
		t.Helper()
		agent := func(name, state, kind string) string {
			return `{"name":"` + name + `","surface":"project.desk","state":` + state + `,"token":{"kind":` + kind + `,"context":"qits"}}`
		}
		code, body := s.do(http.MethodPut, "/workspaces/api/projects/"+projectID+"/agents", s.idp.Mint(t, "qits:system"),
			[]byte(`{"projectSlug":"qits","repositoryName":"wrapper","agents":[`+agent("desk", state, kind)+`,`+agent("fox", `"STOPPED"`, `"named-agent"`)+`]}`))
		var out []struct{ Name, RunState string }
		if err := json.Unmarshal(body, &out); err != nil || code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", state, kind, code, body)
		}
		read := ""
		for _, a := range out {
			read += a.Name + " " + a.RunState + ";"
		}
		return read
	}
	bad := [][2]string{{`"ASLEEP"`, `"desk-session"`}, {`5`, `"desk-session"`}, {`null`, `"desk-session"`}, {`"STOPPED"`, `"root"`}, {`"STOPPED"`, `{}`}}
	for _, c := range bad {
		if got := put(c[0], c[1]); got != "fox STOPPED;" {
			t.Errorf("a new desk of %v: %s", c, got)
		}
	}
	put(`"STOPPED"`, `"desk-session"`)
	for _, c := range bad {
		if got := put(c[0], c[1]); got != "fox STOPPED;desk STOPPED;" {
			t.Errorf("the known desk by %v: %s", c, got)
		}
	}
}
