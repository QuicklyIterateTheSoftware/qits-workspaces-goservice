package agentapi_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
)

func TestAdhocTransitionAPI(t *testing.T) {
	s := startAdhoc(t)
	alice, bob := s.signedIn("alice"), s.signedIn("bob")

	code, a, raw := s.adhoc("POST", adhocPath, alice, `{"projectId":"qits","name":"fox","harness":"CLAUDE"}`)
	if code != 200 {
		t.Fatalf("create: %d %s", code, raw)
	}
	// Mark workspace RUNNING so transition is allowed.
	s.exec("update workspace set runtime_status = 'RUNNING' where id = $1", a.Workspace.ID)

	// Other user is refused: 404 by name, 403 by UUID.
	if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", bob, `{"harness":"AGY"}`); code != 404 {
		t.Fatalf("bob transition by name: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("POST", adhocPath+"/"+a.AgentID+"/transition", bob, `{"harness":"AGY"}`); code != 403 {
		t.Fatalf("bob transition by id: %d %s", code, raw)
	}
	// Same harness is refused (409 ADHOC_SAME_HARNESS).
	if code, v, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{"harness":"CLAUDE"}`); code != 409 || v.Code != agents.CodeAdhocSameHarness {
		t.Fatalf("same harness: %d %s", code, raw)
	}
	// Valid transition CLAUDE -> AGY succeeds (200).
	if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{"harness":"AGY","reason":"manual switch"}`); code != 200 ||
		!strings.Contains(raw, `"status":"HANDOVER"`) || !strings.Contains(raw, `"targetHarness":"AGY"`) {
		t.Fatalf("transition: %d %s", code, raw)
	}
	// Starting a second transition while one is active returns 409.
	if code, v, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{"harness":"KIMI"}`); code != 409 || v.Code != agents.CodeAdhocCannotTransition {
		t.Fatalf("duplicate transition: %d %s", code, raw)
	}
	// Cancel via DELETE succeeds (200).
	if code, _, raw := s.adhoc("DELETE", adhocPath+"/fox/transition", alice, ""); code != 200 || !strings.Contains(raw, `"status":"CANCELLED"`) {
		t.Fatalf("cancel: %d %s", code, raw)
	}
	// Handover-only decommission with null/omitted harness succeeds (200).
	if code, _, raw := s.adhoc("POST", adhocPath+"/fox/transition", alice, `{}`); code != 200 ||
		!strings.Contains(raw, `"status":"HANDOVER"`) || strings.Contains(raw, `"targetHarness"`) {
		t.Fatalf("handover-only: %d %s", code, raw)
	}
}
