package agents_test

// qits-4036: the ACTIVE agent owning a branch is told when the branch failed
// its build, conflicted or moved, once per notice.

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func deliveryListener(t *testing.T, s *agents.Service) eventstream.Listener {
	t.Helper()
	for _, l := range s.Listeners() {
		if l.ConsumerID == agents.DeliveryNoticesID {
			if !slices.Equal(l.Names, []string{agents.NameBranchDeliveryChanged}) {
				t.Fatalf("listener %+v", l)
			}
			return l
		}
	}
	t.Fatal("no branch-delivery notice listener")
	return eventstream.Listener{}
}

// delivered hands a BranchDeliveryChanged to the notice listener, as the bus
// does: what it does not select is never handled. It returns the frame, so a
// test can hand the same one again.
func (e *env) delivered(payload map[string]any) eventstream.Frame {
	e.t.Helper()
	base := map[string]any{"projectId": projectID, "repoId": "repo-svc", "repository": "invoices-service",
		"requestId": "r-7", "qualifiedId": "invoices-service-rr-7", "changedAt": "2026-12-09T10:00:00Z"}
	for k, v := range payload {
		base[k] = v
	}
	raw, err := json.Marshal(base)
	if err != nil {
		e.t.Fatal(err)
	}
	f := eventstream.Frame{ID: uuid.NewString(), Name: agents.NameBranchDeliveryChanged, OccurredAt: time.Now(),
		Payload: string(raw)}
	e.redeliver(f)
	return f
}

func (e *env) redeliver(f eventstream.Frame) {
	e.t.Helper()
	l := deliveryListener(e.t, e.svc)
	if l.Selects != nil && !l.Selects(f) {
		return
	}
	if err := l.Handle(context.Background(), pgx.Tx(nil), f); err != nil {
		e.t.Fatal(err)
	}
	e.idle()
}

func TestTheDeliveryNoticeTexts(t *testing.T) {
	sha, attempt := "abc", "0123456789abcdef"
	cases := []struct {
		e    agents.BranchDeliveryChanged
		keys []string // the second is the version before's
		text string
	}{
		{agents.BranchDeliveryChanged{RepoID: "r", Branch: "ticket/x-1", RequestID: "q", QualifiedID: "s-rr-2",
			Step: "FAILED", Failure: ptr("CI"), FoldSha: &sha},
			[]string{"FAILED:s-rr-2:abc:ticket/x-1", "FAILED:q:abc:r:ticket/x-1"}, "fyi: your ticket/x-1 failed its build in s-rr-2"},
		{agents.BranchDeliveryChanged{RepoID: "r", Branch: "ticket/x-1", RequestID: "q", QualifiedID: "s-rr-2",
			Step: "FAILED", Failure: ptr("AUTOMATION"), FoldSha: &sha},
			[]string{"FAILED:s-rr-2:abc:ticket/x-1", "FAILED:q:abc:r:ticket/x-1"}, "fyi: your ticket/x-1 failed its build in s-rr-2"},
		{agents.BranchDeliveryChanged{RepoID: "r", Branch: "ticket/x-1", RequestID: "q", QualifiedID: "s-rr-2",
			Step: "CONFLICTED", FoldAttempt: &attempt},
			[]string{"CONFLICTED:s-rr-2:0123456789abcdef:ticket/x-1", "CONFLICTED:q:0123456789abcdef:r:ticket/x-1"}, "fyi: your ticket/x-1 conflicts in s-rr-2"},
		{agents.BranchDeliveryChanged{RepoID: "r", Branch: "ticket/x-1", RequestID: "q", QualifiedID: "s-rr-3",
			Step: "MOVED", PreviousRequestID: ptr("p"), PreviousQualifiedID: ptr("s-rr-2")},
			[]string{"MOVED:ticket/x-1:s-rr-2:s-rr-3", "MOVED:r:ticket/x-1:p:q"}, "fyi: your ticket/x-1 moved from s-rr-2 to s-rr-3"},
		{agents.BranchDeliveryChanged{RepoID: "r", Branch: "ticket/x-1", RequestID: "q", QualifiedID: "s-rr-2",
			Step: "FAILED", Failure: ptr("FOLD"),
			FoldAttempt: ptr("missing:The sources could not be folded: ticket/x-1 is not in the githost. A push of it folds again.")},
			[]string{"FAILED:s-rr-2:missing:The sources could not be folded: ticket/x-1 is not in the githost. A push of it folds again.:ticket/x-1",
				"FAILED:q:missing:The sources could not be folded: ticket/x-1 is not in the githost. A push of it folds again.:r:ticket/x-1"},
			"fyi: your ticket/x-1 is missing on the git host; s-rr-2 cannot fold"},
	}
	for _, c := range cases {
		keys, text, ok := agents.DeliveryNotice(c.e)
		if !ok || !slices.Equal(keys, c.keys) || text != c.text {
			t.Errorf("%+v: %q %q %v", c.e, keys, text, ok)
		}
		// Without the technical ids it is said under the readable key.
		c.e.RepoID, c.e.RequestID, c.e.PreviousRequestID = "", "", nil
		if keys, text, ok = agents.DeliveryNotice(c.e); !ok || !slices.Equal(keys, c.keys[:1]) || text != c.text {
			t.Errorf("without ids %+v: %q %q %v", c.e, keys, text, ok)
		}
	}
	silent := []agents.BranchDeliveryChanged{
		// No build of the branch's.
		{RepoID: "r", Branch: "b", RequestID: "q", QualifiedID: "s", Step: "FAILED", Failure: ptr("RELEASE"), FoldSha: &sha},
		{RepoID: "r", Branch: "b", RequestID: "q", QualifiedID: "s", Step: "FAILED", Failure: ptr("DEPLOYMENT"), FoldSha: &sha},
		// Another branch is the missing one.
		{RepoID: "r", Branch: "b", RequestID: "q", QualifiedID: "s", Step: "FAILED", Failure: ptr("FOLD"),
			FoldAttempt: ptr("missing:The sources could not be folded: c is not in the githost.")},
		// A move within one request is none.
		{RepoID: "r", Branch: "b", RequestID: "q", QualifiedID: "s", Step: "MOVED", PreviousRequestID: ptr("q"),
			PreviousQualifiedID: ptr("s")},
		{RepoID: "r", Branch: "b", RequestID: "q", QualifiedID: "s", Step: "JOINED"},
		{RepoID: "r", Branch: "b", RequestID: "q", QualifiedID: "s", Step: "LIVE"},
	}
	for _, e := range silent {
		if key, text, ok := agents.DeliveryNotice(e); ok {
			t.Errorf("%+v said %q under %q", e, text, key)
		}
	}
}

func TestTheBranchsAgentIsToldOfAFailedBuildOnce(t *testing.T) {
	e := newEnv(t)
	id, _ := e.stoppedAgent("w-fail")
	e.repos.ProjectsDown = true // the slug tells whose the branch is (qits-4950)
	text := "fyi: your ticket/w-fail failed its build in invoices-service-rr-7"
	f := e.delivered(map[string]any{"branch": "ticket/w-fail", "step": "FAILED", "failure": "CI", "foldSha": "f1", "projectSlug": "qits"})
	e.repos.ProjectsDown = false
	if got := e.heard(id, text); got != 1 {
		t.Fatalf("told %d times: %q", got, deref(e.row(id).PendingText))
	}
	// The same event again, and the same step announced again under a new id.
	e.redeliver(f)
	e.delivered(map[string]any{"branch": "ticket/w-fail", "step": "FAILED", "failure": "CI", "foldSha": "f1"})
	if got := e.heard(id, text); got != 1 {
		t.Fatalf("a replay told it again: %q", deref(e.row(id).PendingText))
	}
	// A new fold that fails is new news.
	e.delivered(map[string]any{"branch": "ticket/w-fail", "step": "FAILED", "failure": "AUTOMATION", "foldSha": "f2"})
	if got := e.heard(id, text); got != 2 {
		t.Fatalf("a second failed fold told %d: %q", got, deref(e.row(id).PendingText))
	}
	// The release failing is no build of the branch's.
	e.delivered(map[string]any{"branch": "ticket/w-fail", "step": "FAILED", "failure": "RELEASE", "foldSha": "f3"})
	if got := e.heard(id, text); got != 2 {
		t.Fatalf("a failed release was said: %q", deref(e.row(id).PendingText))
	}
}

// A notice given by the version before, which claimed its own key alone, is not given again, nor is one
// of this version by that one. Later the event has no technical ids; that changes nothing.
func TestANoticeIsGivenOnceAcrossTheVersions(t *testing.T) {
	for step, c := range map[string]struct {
		event         map[string]any
		before, after string // the keys
	}{
		"FAILED": {map[string]any{"failure": "CI", "foldSha": "f1"},
			"FAILED:r-7:f1:repo-svc:ticket/w-key", "FAILED:invoices-service-rr-7:f1:ticket/w-key"},
		"CONFLICTED": {map[string]any{"foldAttempt": "a1"},
			"CONFLICTED:r-7:a1:repo-svc:ticket/w-key", "CONFLICTED:invoices-service-rr-7:a1:ticket/w-key"},
		"MOVED": {map[string]any{"previousRequestId": "r-6", "previousQualifiedId": "invoices-service-rr-6"},
			"MOVED:repo-svc:ticket/w-key:r-6:r-7", "MOVED:ticket/w-key:invoices-service-rr-6:invoices-service-rr-7"},
	} {
		t.Run(step, func(t *testing.T) {
			e := newEnv(t)
			id, _ := e.stoppedAgent("w-key")
			q := e.q
			claim := func(key string) int64 {
				n, err := q.ClaimBranchDeliveryNotice(context.Background(), store.ClaimBranchDeliveryNoticeParams{NoticeKey: key,
					AgentID: uuid.New(), EventID: "e", NoticedAt: time.Now()})
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
			c.event["branch"], c.event["step"] = "ticket/w-key", step
			claim(c.before) // told by the version before
			e.delivered(c.event)
			if got := deref(e.row(id).PendingText); got != "" {
				t.Fatalf("told again: %q", got)
			}
			if claim(c.after) != 0 {
				t.Error("the readable key was not claimed beside the old one")
			}
			if _, err := e.db.Exec(context.Background(), "delete from branch_delivery_notice"); err != nil {
				t.Fatal(err)
			}
			e.delivered(c.event)
			told := deref(e.row(id).PendingText)
			if told == "" || claim(c.before) != 0 {
				t.Fatalf("told %q; the version before would tell it again: %v", told, claim(c.before) != 0)
			}
			c.event["repoId"], c.event["requestId"], c.event["previousRequestId"] = nil, nil, nil
			e.delivered(c.event)
			if got := deref(e.row(id).PendingText); got != told {
				t.Fatalf("told again without the ids: %q", got)
			}
		})
	}
}

func TestTheBranchsAgentIsToldOfAConflictNamingTheRequest(t *testing.T) {
	e := newEnv(t)
	id, _ := e.stoppedAgent("w-conflict")
	// A second branch of the item is the agent's too.
	text := "fyi: your ticket/w-conflict-ui conflicts in invoices-service-rr-7"
	f := e.delivered(map[string]any{"branch": "ticket/w-conflict-ui", "step": "CONFLICTED", "foldAttempt": "a1"})
	e.redeliver(f)
	if got := e.heard(id, text); got != 1 {
		t.Fatalf("told %d times: %q", got, deref(e.row(id).PendingText))
	}
}

func TestTheBranchsAgentIsToldOfAMoveNamingBothRequests(t *testing.T) {
	e := newEnv(t)
	id, _ := e.stoppedAgent("w-move")
	text := "fyi: your ticket/w-move moved from invoices-service-rr-6 to invoices-service-rr-7"
	f := e.delivered(map[string]any{"branch": "ticket/w-move", "step": "MOVED", "previousRequestId": "r-6",
		"previousQualifiedId": "invoices-service-rr-6"})
	e.redeliver(f)
	e.delivered(map[string]any{"branch": "ticket/w-move", "step": "MOVED", "previousRequestId": "r-6",
		"previousQualifiedId": "invoices-service-rr-6"})
	if got := e.heard(id, text); got != 1 {
		t.Fatalf("told %d times: %q", got, deref(e.row(id).PendingText))
	}
}

func TestNoActiveOwnerIsNoNotice(t *testing.T) {
	e := newEnv(t)
	id, _ := e.stoppedAgent("w-gone")
	// Another project's branch of the same name is not the agent's.
	e.delivered(map[string]any{"projectId": "00000000-0000-4000-8000-0000000000ff", "branch": "ticket/w-gone",
		"step": "FAILED", "failure": "CI", "foldSha": "f1"})
	// Nor is a branch that merely starts with its wrapper branch.
	e.delivered(map[string]any{"branch": "ticket/w-goner", "step": "FAILED", "failure": "CI", "foldSha": "f1"})
	if p := deref(e.row(id).PendingText); p != "" {
		t.Fatalf("told %q", p)
	}
	// An agent that left ACTIVE hears nothing either, and nothing is claimed for it.
	e.setAgent(id, func(a *store.AgentWorktree) { a.State = apigen.AgentStateObsolete.String() })
	f := e.delivered(map[string]any{"branch": "ticket/w-gone", "step": "FAILED", "failure": "CI", "foldSha": "f1"})
	if p := deref(e.row(id).PendingText); p != "" {
		t.Fatalf("an OBSOLETE agent was told %q", p)
	}
	e.setAgent(id, func(a *store.AgentWorktree) { a.State = apigen.AgentStateActive.String() })
	e.redeliver(f)
	if got := e.heard(id, "fyi: your ticket/w-gone failed its build in invoices-service-rr-7"); got != 1 {
		t.Fatalf("the active owner was told %d times", got)
	}
}

func TestAStaleStepIsNotSaid(t *testing.T) {
	e := newEnv(t)
	id, _ := e.stoppedAgent("w-stale")
	raw, _ := json.Marshal(map[string]any{"projectId": projectID, "repoId": "repo-svc", "branch": "ticket/w-stale",
		"requestId": "r-7", "qualifiedId": "invoices-service-rr-7", "step": "FAILED", "failure": "CI", "foldSha": "f1"})
	e.redeliver(eventstream.Frame{ID: uuid.NewString(), Name: agents.NameBranchDeliveryChanged,
		OccurredAt: time.Now().Add(-48 * time.Hour), Payload: string(raw)})
	if p := deref(e.row(id).PendingText); p != "" {
		t.Fatalf("told %q", p)
	}
}

func TestOnlyTheNoticedStepsAreSelected(t *testing.T) {
	e := newEnv(t)
	l := deliveryListener(t, e.svc)
	for step, want := range map[string]bool{"FAILED": true, "CONFLICTED": true, "MOVED": true, "JOINED": false,
		"LIVE": false, "RELEASED": false, "WITHDRAWN": false} {
		f := eventstream.Frame{ID: uuid.NewString(), Name: agents.NameBranchDeliveryChanged, Payload: `{"step":"` + step + `"}`}
		if got := l.Selects(f); got != want {
			t.Errorf("%s selected %v", step, got)
		}
	}
}

func TestAPersonsBranchForAnItemIsToldToTheItemsAgent(t *testing.T) {
	e := newEnv(t)
	item := uuid.NewString()
	id, _ := e.stoppedAgent(item)
	e.projects.mu.Lock()
	e.projects.items["qits-41"] = agents.WorkItem{ID: item, QualifiedID: "qits-41", ProjectID: projectID, Archetype: "TICKET"}
	e.projects.items["oth-42"] = agents.WorkItem{ID: item, QualifiedID: "oth-42", ProjectID: "another", Archetype: "TICKET"}
	e.projects.mu.Unlock()
	e.delivered(map[string]any{"branch": "external/qits-41-fix", "step": "FAILED", "failure": "CI", "foldSha": "f1"})
	if got := e.heard(id, "fyi: your external/qits-41-fix failed its build in invoices-service-rr-7"); got != 1 {
		t.Fatalf("told %d times: %q", got, deref(e.row(id).PendingText))
	}
	// An item of another project is not the event's.
	e.delivered(map[string]any{"branch": "external/oth-42", "step": "FAILED", "failure": "CI", "foldSha": "f1"})
	if got := e.heard(id, "external/oth-42"); got != 0 {
		t.Fatalf("told of another project's item: %q", deref(e.row(id).PendingText))
	}
}
