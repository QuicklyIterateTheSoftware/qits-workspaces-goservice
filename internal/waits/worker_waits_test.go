package waits_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A worker (qits-5421) is of no project, and neither its row nor its token names one. It declares, lists and
// cancels its own waits, for items of any project, and they wake it.
func TestAWorkerHoldsWaits(t *testing.T) {
	s := startAPI(t)
	const subject = "tok-worker-1"
	id := uuid.New()
	if _, err := s.q.InsertWorkerAgent(t.Context(), store.InsertWorkerAgentParams{ID: id, RepositoryID: lifecycletest.RepoID,
		Surface: ptr("project.agent"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s.exec(t, "update agent_worktree set commissioned_token_subject = $2 where id = $1", id, subject)
	// The claims that CommissionAgent states without a project.
	claims := map[string]any{"context_kind": "workspace", "context_id": "agent-" + id.String(), "agent": id.String(), "agent_id": id.String()}
	me, another := s.bearer(t, subject, claims, "qits:agent"), s.bearer(t, "tok-worker-2", claims, "qits:agent")
	own := "/workspaces/api/agents/" + id.String() + "/waits"
	first, second := item(s, uuid.NewString(), "TICKET"), item(s, uuid.NewString(), "EPIC")

	made := []string{}
	for door, work := range map[string]string{own: first.QualifiedID, anyWaits: second.QualifiedID} {
		r := s.do(t, http.MethodPost, door, me, map[string]any{"label": "look again", "timeout": "PT1H", "work": work})
		want(t, r, 201)
		if r.json(t)["work"] != work {
			t.Errorf("%s: %s", door, r.body)
		}
		made = append(made, r.json(t)["id"].(string))
		want(t, s.do(t, http.MethodPost, door, another, map[string]any{"label": "look again", "timeout": "PT1H", "work": work}), 403)
	}
	slices.Sort(made)
	if got := ids(t, s.do(t, http.MethodGet, anyWaits, me, nil)); !slices.Equal(got, made) {
		t.Fatalf("%v, want %v", got, made)
	}
	s.exec(t, "update agent_wait set expires_at = now() - interval '1 minute' where work_qualified_id = $1", first.QualifiedID)
	s.svc.Sweep(t.Context())
	a, err := s.q.GetAgent(t.Context(), id)
	if err != nil || a.PendingText == nil {
		t.Fatalf("not woken: %v", err)
	}
	contains(t, *a.PendingText, `Your timer "look again" for `+first.QualifiedID+` is up`)
	open := ids(t, s.do(t, http.MethodGet, anyWaits+"?state=OPEN", me, nil))
	if len(open) != 1 {
		t.Fatalf("%v", open)
	}
	want(t, s.do(t, http.MethodDelete, anyWaits+"/"+open[0], me, nil), 200)
}
