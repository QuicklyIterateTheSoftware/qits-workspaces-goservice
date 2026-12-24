package agents_test

// qits-3639: the agents a review-thread comment concerns are told, once per
// comment revision.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const threadRR = "qits-ci-service-rr-12"

// stoppedAgent is a placed agent, then STOPPED: what it is told stays in its
// pending_text, where the test reads it.
func (e *env) stoppedAgent(workID string) (string, string) {
	e.t.Helper()
	id, _ := e.placed(workID, "go")
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(id), "alice"); err != nil {
		e.t.Fatal(err)
	}
	e.idle()
	e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = nil })
	subject := deref(e.row(id).CommissionedTokenSubject)
	if subject == "" {
		e.t.Fatal("a placed agent holds its token")
	}
	return id, subject
}

// heard is how often the agent has been told the text.
func (e *env) heard(id, text string) int {
	return strings.Count(deref(e.row(id).PendingText), text)
}

// commented hands a ReleaseRequestThreadCommented to the thread-notice
// listener.
func (e *env) commented(payload map[string]any) {
	e.t.Helper()
	base := map[string]any{"projectId": projectID, "repoId": repoID, "requestId": "r-12",
		"releaseRequestQualifiedId": threadRR, "threadId": "t-1", "commentId": "c-1", "revision": 1,
		"first": true, "edited": false, "author": "bob", "startedBy": "bob"}
	for k, v := range payload {
		base[k] = v
	}
	raw, err := json.Marshal(base)
	if err != nil {
		e.t.Fatal(err)
	}
	l := threadListener(e.t, e.svc)
	f := eventstream.Frame{ID: uuid.NewString(), Name: agents.NameThreadCommented,
		OccurredAt: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), Payload: string(raw)}
	if err := l.Handle(context.Background(), pgx.Tx(nil), f); err != nil {
		e.t.Fatal(err)
	}
	e.idle()
}

func threadListener(t *testing.T, s *agents.Service) eventstream.Listener {
	t.Helper()
	for _, l := range s.Listeners() {
		if l.ConsumerID == agents.ThreadNoticesID {
			if !slices.Equal(l.Names, []string{agents.NameThreadCommented}) {
				t.Fatalf("listener %+v", l)
			}
			return l
		}
	}
	t.Fatal("no thread-notice listener")
	return eventstream.Listener{}
}

func recipient(principal string, rules ...string) map[string]any {
	return map[string]any{"principal": principal, "rules": rules}
}

func anchorBranch(branch, addedBy, work string) map[string]any {
	return map[string]any{"branch": branch, "addedBy": addedBy, "workQualifiedId": work}
}

func TestTheThreadTurnText(t *testing.T) {
	var e agents.ThreadCommented
	raw := `{"author":"bob","threadId":"t-1","releaseRequestQualifiedId":"x-rr-1","anchor":{"path":"a/b.go","lineStart":3,"lineEnd":7}}`
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		t.Fatal(err)
	}
	want := "(bob commented on review thread t-1 of x-rr-1 at a/b.go:3-7; read it with " +
		"`qits release-request comments --request x-rr-1`)"
	if got := agents.ThreadTurnText(e); got != want {
		t.Fatalf("%q", got)
	}
	e.Edited, e.Anchor.LineEnd = true, 3
	want = "(bob edited a comment on review thread t-1 of x-rr-1 at a/b.go:3; read it with " +
		"`qits release-request comments --request x-rr-1`)"
	if got := agents.ThreadTurnText(e); got != want {
		t.Fatalf("%q", got)
	}
	e.Anchor = nil
	want = "(bob edited a comment on review thread t-1 of x-rr-1; read it with " +
		"`qits release-request comments --request x-rr-1`)"
	if got := agents.ThreadTurnText(e); got != want {
		t.Fatalf("%q", got)
	}
}

func TestAnAgentHearsACommentRevisionOnceWhateverRulesNameIt(t *testing.T) {
	e := newEnv(t)
	id, subject := e.stoppedAgent("w-thread-once")
	text := "(bob commented on review thread t-1 of " + threadRR
	payload := map[string]any{
		"recipients":     []any{recipient(subject, "participant", "mention"), recipient(subject, "anchor")},
		"anchorBranches": []any{anchorBranch("ticket/w-thread-once", subject, "")},
	}
	e.commented(payload)
	if n := e.heard(id, text); n != 1 {
		t.Fatalf("heard %d times: %q", n, deref(e.row(id).PendingText))
	}
	e.commented(payload) // a redelivery
	if n := e.heard(id, text); n != 1 {
		t.Fatalf("a redelivery told it again: %d", n)
	}
	payload["revision"], payload["edited"], payload["first"] = 2, true, false
	e.commented(payload)
	if n := e.heard(id, "(bob edited a comment on review thread t-1 of "+threadRR); n != 1 {
		t.Fatalf("the edit is a revision of its own: %q", deref(e.row(id).PendingText))
	}
	if len(e.payloads(agents.NameThreadUnattended)) != 0 {
		t.Fatal("its branch reached its agent")
	}
}

func TestTheCommentsAuthorIsNotTold(t *testing.T) {
	e := newEnv(t)
	author, authorSubject := e.stoppedAgent("w-thread-author")
	other, otherSubject := e.stoppedAgent("w-thread-other")
	e.commented(map[string]any{"author": authorSubject, "startedBy": authorSubject,
		"recipients":     []any{recipient(authorSubject, "starter"), recipient(otherSubject, "participant")},
		"anchorBranches": []any{anchorBranch("ticket/w-thread-author", authorSubject, "w-thread-author")},
	})
	if p := e.row(author).PendingText; p != nil {
		t.Fatalf("the author was told: %q", *p)
	}
	if e.heard(other, authorSubject+" commented on review thread t-1") != 1 {
		t.Fatalf("the participant was not told: %q", deref(e.row(other).PendingText))
	}
	if len(e.payloads(agents.NameThreadUnattended)) != 0 {
		t.Fatal("the author's own branch is attended")
	}
}

func TestAnAnchorBranchAddedByAPersonReachesTheAgentOfItsItem(t *testing.T) {
	e := newEnv(t)
	item := uuid.NewString()
	id, _ := e.stoppedAgent(item)
	e.projects.mu.Lock()
	e.projects.items["qits-77"] = agents.WorkItem{ID: item, QualifiedID: "qits-77", Archetype: "TICKET"}
	e.projects.mu.Unlock()
	e.commented(map[string]any{"anchorBranches": []any{anchorBranch("ticket/qits-77", "alice", "qits-77")}})
	if e.heard(id, "(bob commented on review thread t-1") != 1 {
		t.Fatalf("the item's agent was not told: %q", deref(e.row(id).PendingText))
	}
	if len(e.payloads(agents.NameThreadUnattended)) != 0 {
		t.Fatal("the branch reached its item's agent")
	}
}

func TestAnAnchorThatReachesNobodyIsAnnouncedUnattendedOnce(t *testing.T) {
	e := newEnv(t)
	payload := map[string]any{"commentId": "c-9", "revision": 3, "anchorBranches": []any{
		anchorBranch("feature/x", "alice", ""), anchorBranch("ticket/qits-404", "dev-qits-maintenance", "qits-404")}}
	e.commented(payload)
	e.commented(payload) // a redelivery
	events := e.bus.Snapshot()
	var unattended []eventstream.Event
	for _, ev := range events {
		if ev.Name == agents.NameThreadUnattended {
			unattended = append(unattended, ev)
		}
	}
	if len(unattended) != 1 {
		t.Fatalf("announced %d times", len(unattended))
	}
	p := e.payloads(agents.NameThreadUnattended)[0]
	if p["commentId"] != "c-9" || p["revision"] != float64(3) || p["threadId"] != "t-1" || p["requestId"] != "r-12" ||
		p["releaseRequestQualifiedId"] != threadRR || p["projectId"] != projectID || p["projectSlug"] != "qits" {
		t.Fatalf("payload %v", p)
	}
	if b, _ := json.Marshal(p["branches"]); string(b) != `["feature/x","ticket/qits-404"]` {
		t.Fatalf("branches %s", b)
	}
	if unattended[0].ID == "" {
		t.Fatal("the announcement's id is fixed by its revision")
	}

	// Another revision is announced on its own.
	payload["revision"] = 4
	e.commented(payload)
	if n := len(e.payloads(agents.NameThreadUnattended)); n != 2 {
		t.Fatalf("announced %d", n)
	}
}

func TestAProjectAgentsAnchorBranchIsAttended(t *testing.T) {
	e := newEnv(t)
	// With no active standing agent matching the subject, it is unattended (qits-4213 removed the qits-agents-service skip).
	e.commented(map[string]any{"anchorBranches": []any{
		anchorBranch("ticket/qits-5", "tok-project-agent-qits-developer", "qits-5"), anchorBranch("feature/x", "alice", "")}})
	if n := len(e.payloads(agents.NameThreadUnattended)); n != 1 {
		t.Fatalf("no active standing agent matches: %d announced, want 1", n)
	}
	// With an active standing agent matching the subject, it is attended and receives a THREAD turn.
	now := time.Now().Truncate(time.Microsecond)
	slot, err := e.q.InsertStandingSlot(context.Background(), store.InsertStandingSlotParams{RepositoryID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	sa, err := e.q.InsertStandingAgent(context.Background(), store.InsertStandingAgentParams{
		ID: uuid.New(), RepositoryID: repoID, ProjectID: ptr(projectID), ProjectSlug: ptr("qits"),
		AgentName: ptr("developer"), Surface: ptr(agents.DefaultStandingSurface), Description: ptr("dev"),
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, QueuedAt: &now,
	})
	if err != nil {
		t.Fatal(err)
	}
	sa.WorkspaceID, sa.RunState = &slot.ID, apigen.AgentRunStateRunning.String()
	sa.CommissionedTokenSubject = ptr("tok-project-agent-qits-developer")
	if _, err := e.q.UpdateAgent(context.Background(), agents.Params(sa)); err != nil {
		t.Fatal(err)
	}
	e.commented(map[string]any{"commentId": "c-3", "anchorBranches": []any{
		anchorBranch("ticket/qits-5", "tok-project-agent-qits-developer", "qits-5")}})
	if n := len(e.payloads(agents.NameThreadUnattended)); n != 1 {
		t.Fatalf("active standing agent should attend the anchor branch: %d announced, want 1", n)
	}
	if got, _ := e.q.GetAgent(context.Background(), sa.ID); got.PendingText == nil || !strings.Contains(*got.PendingText, "review thread") {
		t.Fatalf("standing agent did not receive THREAD turn: %v", got.PendingText)
	}
	// No anchor: nothing to attend.
	e.commented(map[string]any{"commentId": "c-2", "recipients": []any{recipient("alice", "starter")}})
	if n := len(e.payloads(agents.NameThreadUnattended)); n != 1 {
		t.Fatalf("%d announced, want 1", n)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
