package agentapi_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
)

const quotaPath = "/workspaces/api/agents/me/quota"

func TestTheDoorsOfTheQuota(t *testing.T) {
	s := startWorkers(t)
	if _, err := s.db.Exec(t.Context(), `insert into agent_worktree (id, repository_id, kind, harness, state, run_state, created_at, agent_name,
		commissioned_token_id, commissioned_token_subject) values ('00000000-0000-4000-8000-0000000000f1', $1, 'WORKER', 'AGY', 'ACTIVE', 'QUEUED', now(), 'worker-9', 't', 'tok-agy')`,
		wrapperRepo); err != nil {
		t.Fatal(err)
	}
	mine := s.idp.MintWith(t, map[string]any{"sub": "tok-agy", "context_kind": "workspace"}, api.Agent)
	nobody := s.idp.MintWith(t, map[string]any{"sub": "tok-none", "context_kind": "workspace"}, api.Agent)
	reset := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	body := []byte(`{"sessionId":"s-1","model":"gemini-4-neon","email":"someone@example.test","harness":"CLAUDE","limits":[
		{"group":"gemini","window":"FIVE_HOUR","usedPercent":62,"resetsAt":"` + reset + `","email":"someone@example.test"},
		{"group":"else","window":"WEEKLY","usedPercent":99}]}`)
	if code, raw := s.do(http.MethodPost, quotaPath, mine, body); code != 204 || len(raw) != 0 {
		t.Fatalf("%d %s", code, raw)
	}
	if code, raw := s.do(http.MethodPost, quotaPath, nobody, body); code != 404 {
		t.Fatalf("a token without an agent: %d %s", code, raw)
	}
	for _, bad := range []string{`{}`, `{"sessionId":" ","limits":[]}`, `{"sessionId":"s","limits":[{"window":"WEEKLY","usedPercent":"much"}]}`,
		`{"sessionId":"s","limits":[` + strings.Repeat(`{"window":"WEEKLY","usedPercent":1},`, 20) + `{"window":"WEEKLY","usedPercent":1}]}`} {
		if code, raw := s.do(http.MethodPost, quotaPath, mine, []byte(bad)); code != 400 {
			t.Errorf("%.60s: %d %s", bad, code, raw)
		}
	}
	code, raw := s.do(http.MethodGet, "/workspaces/api/quotas", nobody, nil)
	if got := string(raw); code != 200 || strings.Contains(got, "@") || strings.Count(got, `"window"`) != 1 ||
		!strings.Contains(got, `{"harness":"AGY","group":"gemini","window":"FIVE_HOUR","usedPercent":62,"resetsAt":"`+reset+`"`) ||
		!strings.Contains(got, `"harnesses":[{"harness":"AGY","group":"gemini"}]`) {
		t.Fatalf("%d %s", code, raw)
	}
	since := url.QueryEscape(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	for query, want := range map[string]int{"?harness=AGY&since=" + since: 200, "?harness=AGY": 400, "?harness=OTHER&since=" + since: 400} {
		if code, raw := s.do(http.MethodGet, "/workspaces/api/quotas/history"+query, nobody, nil); code != want || (want == 200 && !strings.Contains(string(raw), `"usedPercent":62`)) {
			t.Errorf("%s: %d %s", query, code, raw)
		}
	}
}
