package waits_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/leader"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// adhocAgent inserts an ad-hoc agent that alice leads; its credential's subject is tok-fox.
func (s *apiServer) adhocAgent(t *testing.T) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	now := time.Now().Truncate(time.Microsecond)
	slot, err := s.q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: lifecycletest.RepoID, Leader: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.q.InsertAdhocAgent(ctx, store.InsertAdhocAgentParams{ID: uuid.New(), WorkspaceID: &slot.ID, RepositoryID: lifecycletest.RepoID,
		ProjectSlug: ptr("qits"), AgentName: ptr("fox"), WrapperBranch: ptr("external/fox"),
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, PlacedAt: &now})
	if err != nil {
		t.Fatal(err)
	}
	s.exec(t, "update agent_worktree set commissioned_token_subject = $2 where id = $1", a.ID, "tok-fox")
	return a.ID
}

// A wait's label is said to the agent, so only those who may prompt an ad-hoc agent change its waits.
func TestOnlyItsLeaderThePlatformAndItselfChangeAnAdhocAgentsWaits(t *testing.T) {
	s := startAPI(t)
	a := s.adhocAgent(t)
	path := "/workspaces/api/agents/" + a.String() + "/waits"
	created := s.do(t, http.MethodPost, path, s.bearer(t, "alice", nil, "qits:admin"), aWait())
	want(t, created, 201)
	id := created.json(t)["id"].(string)
	want(t, s.do(t, http.MethodPost, path, s.bearer(t, "qits-projects", nil, "qits:system"), aWait()), 201)
	want(t, s.do(t, http.MethodPost, path, s.bearer(t, "tok-fox", nil, "qits:agent"), aWait()), 201)
	for name, bearer := range map[string]string{
		"another admin":     s.bearer(t, "bob", nil, "qits:admin"),
		"a desk-admin":      s.bearer(t, "desk-session-p", map[string]any{"project": "*"}, "qits:desk-admin", "qits:agent"),
		"an agent of alice": s.bearer(t, "alice", map[string]any{"context_kind": "workspace"}, "qits:admin"),
		"a delegate":        s.bearer(t, "alice", map[string]any{"act": map[string]any{"sub": "qits-projects"}}, "qits:admin"),
		"another agent":     s.bearer(t, "tok-other", nil, "qits:agent"),
		"an admin agent":    s.bearer(t, "tok-admin", nil, "qits:agent", "qits:admin-agent"),
	} {
		for _, r := range []answer{s.do(t, http.MethodPost, path, bearer, aWait()), s.do(t, http.MethodDelete, path+"/"+id, bearer, nil)} {
			if r.status != http.StatusForbidden || r.json(t)["code"] != leader.CodeNotLeader {
				t.Errorf("%s: %d %s", name, r.status, r.body)
			}
		}
	}
	want(t, s.do(t, http.MethodGet, path, s.bearer(t, "bob", nil, "qits:admin"), nil), 200)
	want(t, s.do(t, http.MethodDelete, path+"/"+id, s.bearer(t, "alice", nil, "qits:admin"), nil), 200)
}
