package agentapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func TestListAgentsArchiveAndFilters(t *testing.T) {
	s := start(t)
	s.repos.Byid[wrapperRepo] = lifecycle.RepositoryWithProject{ID: wrapperRepo, Name: "contract-qits", ProjectID: projectID, ProjectSlug: "qits", MainBranch: "main"}
	s.repos.Byid[otherRepo] = lifecycle.RepositoryWithProject{ID: otherRepo, Name: "ledger", ProjectID: otherProjectID, ProjectSlug: "other", MainBranch: "main"}

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	slot := s.slot(wrapperRepo, "ws-contract", apigen.WorkspaceRuntimeStatusRunning.String(), true)

	// 1. OBSOLETE WORK agent (CLAUDE, qits repo), obsolete at +10m.
	s.agent(agentObsolete, &slot, apigen.AgentStateObsolete.String(), apigen.AgentRunStateStopped.String(), epic, wrapperRepo, base.Add(5*time.Minute))
	s.change(agentObsolete, func(a *store.AgentWorktree) {
		t10 := base.Add(10 * time.Minute)
		a.ObsoleteAt = &t10
		a.RemovedAt = nil
		a.LastActivityAt = &t10
	})
	s.exec(`update agent_worktree set session_name = 'export-session' where id = $1`, agentObsolete)

	// 2. REMOVED WORK agent (AGY, deleted repo with repository_project fallback = "qits"), removed at +20m.
	goneID := "00000000-0000-4000-8000-0000000000a3"
	goneRepo := "00000000-0000-4000-8000-000000000099"
	aGone, err := s.q.InsertAgent(context.Background(), store.InsertAgentParams{
		ID: uuid.MustParse(goneID), RepositoryID: goneRepo,
		RepositoryProject: ptr("qits"), RepositoryName: ptr("deleted-repo"),
		WorkID: ptr(bugTicket.id), EntityID: ptr(bugTicket.qualified),
		WrapperBranch: ptr("ticket/" + bugTicket.qualified), Harness: apigen.AgentHarnessAgy.String(),
		EntityTitle: ptr("100% gone_repo ticket"), CreatedAt: base.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	t20 := base.Add(20 * time.Minute)
	aGone.State = apigen.AgentStateRemoved.String()
	aGone.RunState = apigen.AgentRunStateStopped.String()
	aGone.RemovedAt = &t20
	aGone.LastActivityAt = &t20
	s.update(aGone)

	// 3. REMOVED PROJECT agent (AGY, project_slug = "qits", repo not in githost), removed at +25m (newest archived!).
	workerID := "00000000-0000-4000-8000-0000000000a4"
	if _, err := s.q.InsertProjectAgent(context.Background(), store.InsertProjectAgentParams{
		ID: uuid.MustParse(workerID), RepositoryID: "00000000-0000-4000-8000-000000000098",
		ProjectSlug: ptr("qits"), AgentName: ptr("desk-42"), Surface: ptr("project.work"),
		TokenKind: ptr("desk-delivery"), TokenContext: ptr(projectID),
		Harness: apigen.AgentHarnessAgy.String(), RunState: apigen.AgentRunStateStopped.String(),
		CreatedAt: base.Add(1 * time.Minute), QueuedAt: ptr(base.Add(1 * time.Minute)),
	}); err != nil {
		t.Fatal(err)
	}
	s.change(workerID, func(a *store.AgentWorktree) {
		t25 := base.Add(25 * time.Minute)
		a.State = apigen.AgentStateRemoved.String()
		a.RunState = apigen.AgentRunStateStopped.String()
		a.RemovedAt = &t25
		a.LastActivityAt = &t25
	})

	// 4. REMOVED WORK agent in another project ("other"), removed at +22m.
	otherID := "00000000-0000-4000-8000-0000000000a6"
	s.agent(otherID, nil, apigen.AgentStateRemoved.String(), apigen.AgentRunStateStopped.String(), bugTicket, otherRepo, base.Add(3*time.Minute))
	s.change(otherID, func(a *store.AgentWorktree) {
		t22 := base.Add(22 * time.Minute)
		a.RemovedAt = &t22
		a.LastActivityAt = &t22
	})

	// 5. ACTIVE agent (inserted after REMOVED agents of bugTicket; must be excluded from state=ARCHIVED).
	s.agent(agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String(), bugTicket, wrapperRepo, base.Add(30*time.Minute))

	get := func(query string) (int, []byte, apigen.Response2) {
		t.Helper()
		code, raw := s.do(http.MethodGet, "/workspaces/api/agents"+query, s.bearer, nil)
		var resp apigen.Response2
		if code == http.StatusOK {
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatalf("unmarshal %s: %v (%s)", query, err, raw)
			}
		}
		return code, raw, resp
	}
	idsOf := func(resp apigen.Response2) string {
		ids := make([]string, len(resp.Agents))
		for i, a := range resp.Agents {
			ids[i] = a.AgentID
		}
		return strings.Join(ids, ",")
	}

	// Unbounded state=archived: all 4 archived newest-first, hasMore omitted from JSON!
	code, raw, resp := get("?state=archived")
	if code != http.StatusOK {
		t.Fatalf("state=archived: %d %s", code, raw)
	}
	if strings.Contains(string(raw), "hasMore") {
		t.Fatalf("unbounded response must omit hasMore, got %s", raw)
	}
	if got, want := idsOf(resp), strings.Join([]string{workerID, otherID, goneID, agentObsolete}, ","); got != want {
		t.Fatalf("state=archived order: got %s, want %s", got, want)
	}

	// Paginated without projectId: limit=2&offset=0 -> hasMore=true; offset=2 -> hasMore=false.
	code, _, resp = get("?state=ARCHIVED&limit=2&offset=0")
	if code != http.StatusOK || resp.HasMore == nil || !*resp.HasMore {
		t.Fatalf("page 1: code=%d hasMore=%v", code, resp.HasMore)
	}
	if got, want := idsOf(resp), strings.Join([]string{workerID, otherID}, ","); got != want {
		t.Fatalf("page 1 ids: got %s, want %s", got, want)
	}
	code, _, resp = get("?state=ARCHIVED&limit=2&offset=2")
	if code != http.StatusOK || resp.HasMore == nil || *resp.HasMore {
		t.Fatalf("page 2: code=%d hasMore=%v", code, resp.HasMore)
	}
	if got, want := idsOf(resp), strings.Join([]string{goneID, agentObsolete}, ","); got != want {
		t.Fatalf("page 2 ids: got %s, want %s", got, want)
	}

	// projectId=qits matches project_slug (worker), repository_project fallback (gone repo), and live repo (obsolete), excluding otherID!
	// And pagination is applied AFTER projectId filtering so page sizes and hasMore are exact.
	code, _, resp = get("?state=ARCHIVED&projectId=qits&limit=2&offset=0")
	if code != http.StatusOK || resp.HasMore == nil || !*resp.HasMore {
		t.Fatalf("project page 1: code=%d hasMore=%v", code, resp.HasMore)
	}
	if got, want := idsOf(resp), strings.Join([]string{workerID, goneID}, ","); got != want {
		t.Fatalf("project page 1 ids: got %s, want %s", got, want)
	}
	code, _, resp = get("?state=ARCHIVED&projectId=qits&limit=2&offset=2")
	if code != http.StatusOK || resp.HasMore == nil || *resp.HasMore {
		t.Fatalf("project page 2: code=%d hasMore=%v", code, resp.HasMore)
	}
	if got, want := idsOf(resp), agentObsolete; got != want {
		t.Fatalf("project page 2 ids: got %s, want %s", got, want)
	}

	// kind, harness, and q filters (case-insensitive, %/_ escaped).
	code, _, resp = get("?state=ARCHIVED&kind=project")
	if code != http.StatusOK || idsOf(resp) != workerID {
		t.Fatalf("kind=project: code=%d ids=%s", code, idsOf(resp))
	}
	code, _, resp = get("?state=ARCHIVED&harness=agy&projectId=qits")
	if code != http.StatusOK || idsOf(resp) != strings.Join([]string{workerID, goneID}, ",") {
		t.Fatalf("harness=agy: code=%d ids=%s", code, idsOf(resp))
	}
	code, _, resp = get("?state=ARCHIVED&q=100%25+gone_repo")
	if code != http.StatusOK || idsOf(resp) != goneID {
		t.Fatalf("q with %% and _: code=%d ids=%s", code, idsOf(resp))
	}
	code, _, resp = get("?state=ARCHIVED&q=EXPORT-SESSION")
	if code != http.StatusOK || idsOf(resp) != agentObsolete {
		t.Fatalf("q sessionName: code=%d ids=%s", code, idsOf(resp))
	}

	// Invalid parameters.
	for query, wantCode := range map[string]int{
		"?state=NOPE":   http.StatusNotFound,
		"?kind=NOPE":    http.StatusNotFound,
		"?harness=NOPE": http.StatusNotFound,
		"?limit=0":      http.StatusBadRequest,
		"?limit=201":    http.StatusBadRequest,
		"?limit=abc":    http.StatusBadRequest,
		"?limit=":       http.StatusBadRequest,
		"?offset=-1":    http.StatusBadRequest,
		"?offset=abc":   http.StatusBadRequest,
		"?offset=":      http.StatusBadRequest,
	} {
		if c, raw, _ := get(query); c != wantCode {
			t.Fatalf("%s: got %d (%s), want %d", fmt.Sprint(query), c, raw, wantCode)
		}
	}
}
