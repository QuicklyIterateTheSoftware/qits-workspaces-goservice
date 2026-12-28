package agentapi_test

import (
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
)

// A value of endSession that is no instant is wrong with its agent alone, which is skipped (qits-5513).
func TestAnEndOfASessionWithoutAnInstantSkipsItsAgentAlone(t *testing.T) {
	s := start(t)
	s.named()
	platform := s.idp.MintWith(t, map[string]any{"sub": "qits-projects"}, api.System)
	agent := func(name, end string) string {
		return `{"name":"` + name + `","surface":"project.work","state":"STOPPED","token":{"kind":"named-agent","context":"` + projectID + `"}` + end + `}`
	}
	for _, at := range []string{`"yesterday"`, `5`, `null`, `"2026-01-01T00:00:00Z"`} {
		body := `{"projectSlug":"qits","repositoryId":"` + wrapperRepo + `","agents":[` +
			agent("one", `,"endSession":{"sessionId":"s","askedAt":`+at+`}`) + `,` + agent("two", "") + `]}`
		code, out := s.do(http.MethodPut, "/workspaces/api/projects/"+projectID+"/agents", platform, []byte(body))
		if code != http.StatusOK || !strings.Contains(string(out), `"name":"two"`) || strings.Contains(string(out), `"name":"one"`) != strings.Contains(at, "2026") {
			t.Errorf("askedAt %s: %d %s", at, code, out)
		}
	}
}
