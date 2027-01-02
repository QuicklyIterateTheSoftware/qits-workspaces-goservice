package agentapi_test

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

func TestAdhocTransitionAPI(t *testing.T) {
	s := startAdhoc(t)
	alice, bob := s.signedIn("alice"), s.signedIn("bob")
	aliceBrowser := s.idp.MintWith(t, map[string]any{"sub": "alice"}, api.Admin)
	aliceNonAdmin := s.idp.MintWith(t, map[string]any{"sub": "alice", "credential_type": "cli"}, api.Desk)

	code, a, raw := s.adhoc("POST", adhocPath, alice, `{"projectId":"qits","name":"fox","harness":"CLAUDE"}`)
	if code != 200 {
		t.Fatalf("create: %d %s", code, raw)
	}
	// Mark workspace RUNNING so transition is allowed.
	s.exec("update workspace set runtime_status = 'RUNNING' where id = $1", a.Workspace.ID)

	// GET /transition/targets with CLI token (admin person) returns harness:AGY and bearer:ADMIN.
	code, rawBytes := s.do("GET", adhocPath+"/fox/transition/targets", alice, nil)
	if code != 200 {
		t.Fatalf("targets CLI: %d %s", code, rawBytes)
	}
	var listed apigen.AgentTransitionTargets
	if err := json.Unmarshal(rawBytes, &listed); err != nil {
		t.Fatalf("unmarshal targets: %v %s", err, rawBytes)
	}
	if len(listed.Targets) != 2 || listed.Targets[0].ID != "harness:AGY" || listed.Targets[1].ID != "bearer:ADMIN" {
		t.Fatalf("unexpected targets for admin CLI: %+v", listed.Targets)
	}

	// GET /transition/targets with browser session is admitted and returns the same targets.
	if code, rawBytes := s.do("GET", adhocPath+"/fox/transition/targets", aliceBrowser, nil); code != 200 ||
		!strings.Contains(string(rawBytes), `"id":"harness:AGY"`) || !strings.Contains(string(rawBytes), `"id":"bearer:ADMIN"`) {
		t.Fatalf("targets browser: %d %s", code, rawBytes)
	}

	// GET /transition/targets for non-admin person omits bearer:ADMIN.
	if code, rawBytes := s.do("GET", adhocPath+"/fox/transition/targets", aliceNonAdmin, nil); code != 200 ||
		!strings.Contains(string(rawBytes), `"id":"harness:AGY"`) || strings.Contains(string(rawBytes), `"id":"bearer:ADMIN"`) {
		t.Fatalf("targets non-admin: %d %s", code, rawBytes)
	}

	// GET /transition/targets for other user: 404 by name, 403 by UUID.
	if code, _, raw := s.adhoc("GET", adhocPath+"/fox/transition/targets", bob, ""); code != 404 {
		t.Fatalf("bob targets by name: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("GET", adhocPath+"/"+a.AgentID+"/transition/targets", bob, ""); code != 403 {
		t.Fatalf("bob targets by id: %d %s", code, raw)
	}

	// POST other user is refused: 404 by name, 403 by UUID.
	if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", bob, `{"harness":"AGY"}`); code != 404 {
		t.Fatalf("bob transition by name: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("POST", adhocPath+"/"+a.AgentID+"/transition", bob, `{"harness":"AGY"}`); code != 403 {
		t.Fatalf("bob transition by id: %d %s", code, raw)
	}

	// Conflicting target + harness -> 400.
	if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{"target":"harness:AGY","harness":"AGY"}`); code != 400 {
		t.Fatalf("conflicting target+harness: %d %s", code, raw)
	}
	// Unknown targets -> 400.
	for _, bad := range []string{`{"target":"bogus:FOO"}`, `{"target":"harness:KIMI"}`, `{"target":"bearer:SUPER"}`} {
		if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, bad); code != 400 {
			t.Fatalf("bad target %s: %d %s", bad, code, raw)
		}
	}

	// Non-admin caller escalating to bearer:ADMIN -> 403 ADHOC_ADMIN_ONLY.
	if code, v, raw := s.adhoc("POST", adhocPath+"/fox/transition", aliceNonAdmin, `{"target":"bearer:ADMIN"}`); code != 403 || v.Code != agents.CodeAdhocAdminOnly {
		t.Fatalf("non-admin escalate: %d %s", code, raw)
	}

	// Same harness -> 409 ADHOC_SAME_HARNESS; same bearer -> 409 ADHOC_SAME_BEARER.
	if code, v, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{"harness":"CLAUDE"}`); code != 409 || v.Code != agents.CodeAdhocSameHarness {
		t.Fatalf("same harness: %d %s", code, raw)
	}
	if code, v, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{"target":"bearer:NORMAL"}`); code != 409 || v.Code != agents.CodeAdhocSameBearer {
		t.Fatalf("same bearer: %d %s", code, raw)
	}

	// Valid transition via target: bearer:ADMIN from browser session succeeds (200) and exposes target fields.
	if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", aliceBrowser, `{"target":"bearer:ADMIN","reason":"need admin"}`); code != 200 ||
		!strings.Contains(raw, `"status":"HANDOVER"`) ||
		!strings.Contains(raw, `"targetId":"bearer:ADMIN"`) ||
		!strings.Contains(raw, `"targetLabel":"Admin"`) ||
		!strings.Contains(raw, `"targetKind":"BEARER"`) ||
		!strings.Contains(raw, `"targetAdmin":true`) ||
		!strings.Contains(raw, `"targetHarness":"CLAUDE"`) {
		t.Fatalf("bearer transition: %d %s", code, raw)
	}

	// While transition is active, GET /transition/targets returns {"targets":[]}.
	if code, rawBytes := s.do("GET", adhocPath+"/fox/transition/targets", alice, nil); code != 200 || strings.TrimSpace(string(rawBytes)) != `{"targets":[]}` {
		t.Fatalf("targets while transitioning: %d %q", code, rawBytes)
	}

	// Starting a second transition while one is active returns 409.
	if code, v, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{"target":"harness:AGY"}`); code != 409 || v.Code != agents.CodeAdhocCannotTransition {
		t.Fatalf("duplicate transition: %d %s", code, raw)
	}

	// Cancel via DELETE from browser session succeeds (200).
	if code, _, raw := s.adhoc("DELETE", adhocPath+"/fox/transition", aliceBrowser, ""); code != 200 || !strings.Contains(raw, `"status":"CANCELLED"`) {
		t.Fatalf("cancel: %d %s", code, raw)
	}

	// Deprecated harness alias still succeeds (200) and populates targetId/targetLabel/targetKind/targetAdmin.
	if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{"harness":"AGY","reason":"legacy switch"}`); code != 200 ||
		!strings.Contains(raw, `"status":"HANDOVER"`) ||
		!strings.Contains(raw, `"targetHarness":"AGY"`) ||
		!strings.Contains(raw, `"targetId":"harness:AGY"`) ||
		!strings.Contains(raw, `"targetLabel":"Antigravity"`) ||
		!strings.Contains(raw, `"targetKind":"HARNESS"`) ||
		!strings.Contains(raw, `"targetAdmin":false`) {
		t.Fatalf("legacy harness transition: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("DELETE", adhocPath+"/fox/transition", alice, ""); code != 200 {
		t.Fatalf("cancel legacy: %d %s", code, raw)
	}

	// Target with explicit null harness is allowed.
	if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{"target":"harness:AGY","harness":null}`); code != 200 ||
		!strings.Contains(raw, `"targetId":"harness:AGY"`) {
		t.Fatalf("target with null harness: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("DELETE", adhocPath+"/fox/transition", alice, ""); code != 200 {
		t.Fatalf("cancel target+null: %d %s", code, raw)
	}

	// Handover-only decommission with {} omits all target fields.
	if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{}`); code != 200 ||
		!strings.Contains(raw, `"status":"HANDOVER"`) ||
		strings.Contains(raw, `"targetHarness"`) ||
		strings.Contains(raw, `"targetId"`) ||
		strings.Contains(raw, `"targetLabel"`) ||
		strings.Contains(raw, `"targetKind"`) ||
		strings.Contains(raw, `"targetAdmin"`) {
		t.Fatalf("handover-only: %d %s", code, raw)
	}
}

func TestAdhocTransitionTargetsAndRefusalsForAdminAgentAndNodeHome(t *testing.T) {
	s := startAdhoc(t)
	alice := s.signedIn("alice")
	aliceNonAdmin := s.idp.MintWith(t, map[string]any{"sub": "alice", "credential_type": "cli"}, api.Desk)

	boss := s.adhocAgent(alice, "boss", "", true)
	helper := s.adhocAgent(alice, "helper", boss.Workspace.WorkspaceID, false)
	s.exec("update workspace set runtime_status = 'RUNNING' where id = $1", boss.Workspace.ID)
	bossBearer := s.ofAdminAgent("boss")

	// Admin agent querying itself gets empty targets [] and POST gets 409 ADHOC_ITSELF.
	if code, rawBytes := s.do("GET", adhocPath+"/boss/transition/targets", bossBearer, nil); code != 200 || strings.TrimSpace(string(rawBytes)) != `{"targets":[]}` {
		t.Fatalf("boss targets on self: %d %q", code, rawBytes)
	}
	if code, v, raw := s.adhoc("POST", adhocPath+"/boss/transition", bossBearer, `{"target":"bearer:NORMAL"}`); code != 409 || v.Code != agents.CodeAdhocItself {
		t.Fatalf("boss transition self: %d %s", code, raw)
	}

	// Admin agent querying sibling normal agent does NOT see bearer:ADMIN and gets 403 ADHOC_ADMIN_ONLY on POST.
	if code, rawBytes := s.do("GET", adhocPath+"/helper/transition/targets", bossBearer, nil); code != 200 ||
		!strings.Contains(string(rawBytes), `"id":"harness:AGY"`) || strings.Contains(string(rawBytes), `"id":"bearer:ADMIN"`) {
		t.Fatalf("boss targets on helper: %d %s", code, rawBytes)
	}
	if code, v, raw := s.adhoc("POST", adhocPath+"/helper/transition", bossBearer, `{"target":"bearer:ADMIN"}`); code != 403 || v.Code != agents.CodeAdhocAdminOnly {
		t.Fatalf("boss escalate helper: %d %s", code, raw)
	}

	// Demoted leader on admin agent gets empty targets [] and 403 ADHOC_ADMIN_ONLY on replacement POST.
	if code, rawBytes := s.do("GET", adhocPath+"/boss/transition/targets", aliceNonAdmin, nil); code != 200 || strings.TrimSpace(string(rawBytes)) != `{"targets":[]}` {
		t.Fatalf("demoted targets on boss: %d %q", code, rawBytes)
	}
	if code, v, raw := s.adhoc("POST", adhocPath+"/boss/transition", aliceNonAdmin, `{"target":"bearer:NORMAL"}`); code != 403 || v.Code != agents.CodeAdhocAdminOnly {
		t.Fatalf("demoted transition boss: %d %s", code, raw)
	}

	// Stopped agent returns {"targets":[]}.
	s.exec("update agent_worktree set run_state = 'STOPPED' where id = $1", helper.AgentID)
	if code, rawBytes := s.do("GET", adhocPath+"/helper/transition/targets", alice, nil); code != 200 || strings.TrimSpace(string(rawBytes)) != `{"targets":[]}` {
		t.Fatalf("stopped targets: %d %q", code, rawBytes)
	}

	// Node-hosted agent never sees bearer:ADMIN and refuses escalation with 403 ADHOC_ADMIN_ONLY.
	code, nodeAgent, raw := s.adhoc("POST", adhocPath, alice, `{"projectId":"qits","name":"cloud","harness":"CLAUDE","home":"nodes"}`)
	if code != 200 {
		t.Fatalf("create node adhoc: %d %s", code, raw)
	}
	s.exec("update workspace set runtime_status = 'RUNNING' where id = $1", nodeAgent.Workspace.ID)
	if code, rawBytes := s.do("GET", adhocPath+"/cloud/transition/targets", alice, nil); code != 200 ||
		!strings.Contains(string(rawBytes), `"id":"harness:AGY"`) || strings.Contains(string(rawBytes), `"id":"bearer:ADMIN"`) {
		t.Fatalf("node targets: %d %s", code, rawBytes)
	}
	if code, v, raw := s.adhoc("POST", adhocPath+"/cloud/transition", alice, `{"target":"bearer:ADMIN"}`); code != 403 || v.Code != agents.CodeAdhocAdminOnly {
		t.Fatalf("node escalate: %d %s", code, raw)
	}
}
