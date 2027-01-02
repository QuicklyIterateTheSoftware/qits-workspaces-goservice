package agentapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

func TestSetAgentHarnessPinLifecycleAndValidation(t *testing.T) {
	s := start(t)
	slot := s.slot(wrapperRepo, "ws-pin", apigen.WorkspaceRuntimeStatusQueued.String(), false)
	s.byState(agentObsolete, &slot, apigen.AgentStateObsolete.String(), apigen.AgentRunStateStopped.String())
	removedID := "00000000-0000-4000-8000-0000000000a3"
	s.byState(removedID, &slot, apigen.AgentStateRemoved.String(), apigen.AgentRunStateStopped.String())
	s.byState(agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())

	// Default is false on GET /agents/{id} and GET /agents.
	code, raw := s.do(http.MethodGet, "/workspaces/api/agents/"+agentActive, s.bearer, nil)
	if code != http.StatusOK {
		t.Fatalf("get agent: %d %s", code, raw)
	}
	var got apigen.AgentDto
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode agent: %v (%s)", err, raw)
	}
	if got.HarnessPinned || !strings.Contains(string(raw), `"harnessPinned":false`) {
		t.Fatalf("default harnessPinned = %v, body = %s", got.HarnessPinned, raw)
	}

	path := "/workspaces/api/agents/" + agentActive + "/harness-pin"

	// Pin -> 200 harnessPinned: true (and idempotent repeat).
	for i := range 2 {
		code, raw = s.do(http.MethodPut, path, s.bearer, []byte(`{"pinned":true}`))
		if code != http.StatusOK {
			t.Fatalf("pin[%d]: %d %s", i, code, raw)
		}
		if err := json.Unmarshal(raw, &got); err != nil || !got.HarnessPinned {
			t.Fatalf("pin[%d]: got=%+v err=%v raw=%s", i, got.HarnessPinned, err, raw)
		}
	}
	if row, err := s.q.GetAgent(t.Context(), mustUUID(agentActive)); err != nil || !row.HarnessPinned {
		t.Fatalf("persisted pinned = %v err = %v", row.HarnessPinned, err)
	}

	// Unpin -> 200 harnessPinned: false (and idempotent repeat).
	for i := range 2 {
		code, raw = s.do(http.MethodPut, path, s.bearer, []byte(`{"pinned":false}`))
		if code != http.StatusOK {
			t.Fatalf("unpin[%d]: %d %s", i, code, raw)
		}
		if err := json.Unmarshal(raw, &got); err != nil || got.HarnessPinned {
			t.Fatalf("unpin[%d]: got=%+v err=%v raw=%s", i, got.HarnessPinned, err, raw)
		}
	}
	if row, err := s.q.GetAgent(t.Context(), mustUUID(agentActive)); err != nil || row.HarnessPinned {
		t.Fatalf("persisted unpinned = %v err = %v", row.HarnessPinned, err)
	}

	// 400 on missing, null, non-boolean, or invalid JSON body.
	for _, body := range []string{`{}`, `{"pinned":null}`, `{"pinned":"true"}`, `{"pinned":1}`, `{`} {
		code, raw = s.do(http.MethodPut, path, s.bearer, []byte(body))
		if code != http.StatusBadRequest {
			t.Errorf("bad body %s: %d %s, want 400", body, code, raw)
		}
	}

	// 404 on malformed UUID and unknown agent.
	for _, id := range []string{"not-a-uuid", "00000000-0000-4000-8000-0000000000ee"} {
		code, raw = s.do(http.MethodPut, "/workspaces/api/agents/"+id+"/harness-pin", s.bearer, []byte(`{"pinned":true}`))
		if code != http.StatusNotFound {
			t.Errorf("unknown id %s: %d %s, want 404", id, code, raw)
		}
	}

	// 409 on REMOVED and OBSOLETE agents.
	code, raw = s.do(http.MethodPut, "/workspaces/api/agents/"+removedID+"/harness-pin", s.bearer, []byte(`{"pinned":true}`))
	expect(t, "removed agent", code, raw, http.StatusConflict, agents.CodeRemoved)

	code, raw = s.do(http.MethodPut, "/workspaces/api/agents/"+agentObsolete+"/harness-pin", s.bearer, []byte(`{"pinned":true}`))
	expect(t, "obsolete agent", code, raw, http.StatusConflict, agents.CodeNotActive)

	// Role checks: qits:agent refused 403; people roles and system admitted.
	agentToken := s.idp.MintWith(t, map[string]any{"sub": "tok-1", "context_kind": "workspace"}, api.Agent)
	if code, _ = s.do(http.MethodPut, path, agentToken, []byte(`{"pinned":true}`)); code != http.StatusForbidden {
		t.Errorf("qits:agent: %d, want 403", code)
	}
	for name, token := range map[string]string{
		"admin":       s.idp.Mint(t, api.Admin),
		"admin-agent": s.idp.Mint(t, api.AdminAgent),
		"desk-admin":  s.idp.MintWith(t, map[string]any{"project": projectID}, api.DeskAdmin),
		"desk":        s.desk(projectID),
		"system":      s.idp.Mint(t, api.System),
	} {
		if code, raw = s.do(http.MethodPut, path, token, []byte(`{"pinned":true}`)); code != http.StatusOK {
			t.Errorf("%s: %d %s, want 200", name, code, raw)
		}
	}
	otherDeskAdmin := s.idp.MintWith(t, map[string]any{"project": otherProjectID}, api.DeskAdmin)
	code, raw = s.do(http.MethodPut, path, otherDeskAdmin, []byte(`{"pinned":true}`))
	expect(t, "other project desk-admin", code, raw, http.StatusForbidden, ownProjectRefusal)
}

func TestSetAgentHarnessPinAdhocOwnership(t *testing.T) {
	s := startAdhoc(t)
	mint := func(claims map[string]any, roles ...string) string { return s.idp.MintWith(t, claims, roles...) }
	alice := s.signedIn("alice")
	demoted := s.idp.MintWith(t, map[string]any{"sub": "alice", "credential_type": "cli"}, api.AdminAgent)

	// Ordinary ad-hoc agent and admin ad-hoc agent in alice's workspace.
	boss := s.adhocAgent(alice, "boss", "", true)
	fox := s.adhocAgent(alice, "fox", boss.Workspace.WorkspaceID, false)

	pinPath := func(id string) string { return "/workspaces/api/agents/" + id + "/harness-pin" }

	// Non-leaders refused with 403 ADHOC_NOT_LEADER.
	for name, bearer := range map[string]string{
		"another admin":     s.bearer,
		"bob":               s.signedIn("bob"),
		"an agent of alice": s.signedIn("alice", map[string]any{"context_kind": "workspace"}),
		"the desk of alice": s.signedIn("alice", map[string]any{"context_kind": "desk"}),
		"a delegate":        s.signedIn("alice", map[string]any{"act": map[string]any{"sub": "qits-projects"}}),
	} {
		code, v, raw := s.adhoc(http.MethodPut, pinPath(fox.AgentID), bearer, `{"pinned":true}`)
		if code != http.StatusForbidden || v.Code != agents.CodeAdhocNotLeader {
			t.Errorf("%s pinning fox: %d %s", name, code, raw)
		}
	}

	// Leader CLI session, leader browser session, and platform system all succeed.
	for name, bearer := range map[string]string{
		"alice CLI":         alice,
		"alice browser":     mint(map[string]any{"sub": "alice", "credential_type": "session"}, api.Admin),
		"platform qits:sys": mint(map[string]any{"sub": "qits-projects"}, api.System),
	} {
		code, _, raw := s.adhoc(http.MethodPut, pinPath(fox.AgentID), bearer, `{"pinned":true}`)
		if code != http.StatusOK || !strings.Contains(raw, `"harnessPinned":true`) {
			t.Errorf("%s pinning fox: %d %s", name, code, raw)
		}
	}

	// AdhocAgentDto inherits harnessPinned.
	if code, _, raw := s.adhoc(http.MethodGet, adhocPath+"/fox", alice, ""); code != http.StatusOK || !strings.Contains(raw, `"harnessPinned":true`) {
		t.Fatalf("get adhoc fox: %d %s", code, raw)
	}

	// Admin ad-hoc agent: demoted leader gets 403 ADHOC_ADMIN_ONLY; admin leader succeeds.
	if code, v, raw := s.adhoc(http.MethodPut, pinPath(boss.AgentID), demoted, `{"pinned":true}`); code != http.StatusForbidden || v.Code != agents.CodeAdhocAdminOnly {
		t.Errorf("demoted leader on admin agent: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc(http.MethodPut, pinPath(boss.AgentID), alice, `{"pinned":true}`); code != http.StatusOK || !strings.Contains(raw, `"harnessPinned":true`) {
		t.Errorf("admin leader on admin agent: %d %s", code, raw)
	}

	// Admin agent in same workspace may pin a sibling ad-hoc agent, but not itself.
	bossBearer := s.ofAdminAgent("boss")
	if code, _, raw := s.adhoc(http.MethodPut, pinPath(fox.AgentID), bossBearer, `{"pinned":false}`); code != http.StatusOK || !strings.Contains(raw, `"harnessPinned":false`) {
		t.Errorf("admin agent pinning sibling: %d %s", code, raw)
	}
	if code, v, raw := s.adhoc(http.MethodPut, pinPath(boss.AgentID), bossBearer, `{"pinned":false}`); code != http.StatusForbidden || v.Code != agents.CodeAdhocNotLeader {
		t.Errorf("admin agent pinning itself: %d %s", code, raw)
	}
}

func TestWorkerExposesHarnessPinned(t *testing.T) {
	s := startWorkers(t)
	code, raw := s.do(http.MethodPost, workersPath, s.platform(), []byte(`{"prompt":"go"}`))
	var w apigen.Worker
	if err := json.Unmarshal(raw, &w); err != nil || code != http.StatusOK {
		t.Fatalf("create worker: %d %s", code, raw)
	}
	if w.HarnessPinned || !strings.Contains(string(raw), `"harnessPinned":false`) {
		t.Fatalf("new worker harnessPinned = %v raw = %s", w.HarnessPinned, raw)
	}

	// Pin via PUT /workspaces/api/agents/{id}/harness-pin and verify GET /workspaces/api/workers reflects it.
	code, raw = s.do(http.MethodPut, "/workspaces/api/agents/"+w.ID+"/harness-pin", s.bearer, []byte(`{"pinned":true}`))
	if code != http.StatusOK || !strings.Contains(string(raw), `"harnessPinned":true`) {
		t.Fatalf("pin worker: %d %s", code, raw)
	}
	code, raw = s.do(http.MethodGet, workersPath, s.bearer, nil)
	if code != http.StatusOK {
		t.Fatalf("list workers: %d %s", code, raw)
	}
	var list apigen.WorkerList
	if err := json.Unmarshal(raw, &list); err != nil || len(list.Workers) != 1 || !list.Workers[0].HarnessPinned {
		t.Fatalf("list workers after pin: %+v err=%v raw=%s", list.Workers, err, raw)
	}
}
