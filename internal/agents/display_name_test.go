package agents_test

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

func TestAnAdhocAgentIsShownByItsNumber(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	e.projects.mu.Lock()
	e.projects.decls = append(e.projects.decls, agents.ProjectDecl{Slug: "ledger"})
	e.projects.repos = append(e.projects.repos, lifecycle.Repository{ID: "other", Name: "ledger-ledger"})
	e.projects.mu.Unlock()
	shown := func(a agents.AdhocAgent, want string) {
		t.Helper()
		if got := e.adhocOf(a.AgentID).DisplayName; got != want || a.DisplayName != want {
			t.Fatalf("%s is shown as %q, created as %q, want %q", a.Name, got, a.DisplayName, want)
		}
	}
	one := e.adhoc("")
	shown(one, "Ad hoc 1")
	shown(e.adhoc("fox"), "fox")
	shown(e.adhoc("adhoc-cobalt-elk"), "adhoc-cobalt-elk") // a person chose it
	shown(e.adhoc("", func(r *agents.AdhocRequest) { r.ProjectID, r.Caller = "ledger", agents.AdhocPerson(alice) }), "Ad hoc 2")
	if one.WrapperBranch != "external/"+one.Name {
		t.Fatalf("branch %s of %s", one.WrapperBranch, one.Name)
	}

	if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), one.AgentID, "", "alice"); err != nil {
		t.Fatal(err)
	}
	shown(e.adhoc(""), "Ad hoc 3")
	shown(one, "Ad hoc 1")
	if _, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), one.AgentID, true, "alice"); err != nil {
		t.Fatal(err)
	}
	shown(e.adhoc(""), "Ad hoc 1")
	// One number is one agent, also where a removed one is still named.
	if gone, err := e.svc.Get(ctx, uuid.MustParse(one.AgentID)); err != nil || gone.DisplayName != one.Name {
		t.Fatalf("removed: %q %v", gone.DisplayName, err)
	}
}

func TestAdhocAgentsCreatedAtOnceHaveTheirOwnNumbers(t *testing.T) {
	e := newAdhocEnv(t)
	names := make([]string, 4)
	var all sync.WaitGroup
	for i := range names {
		all.Go(func() {
			a, err := e.svc.CreateAdhoc(context.Background(), agents.AdhocRequest{Caller: agents.AdhocPerson(alice), By: "alice", ProjectID: "qits"})
			if err != nil {
				t.Error(err)
			}
			names[i] = a.DisplayName
		})
	}
	all.Wait()
	e.idle()
	slices.Sort(names)
	if want := []string{"Ad hoc 1", "Ad hoc 2", "Ad hoc 3", "Ad hoc 4"}; !slices.Equal(names, want) {
		t.Fatalf("%q", names)
	}
}

func TestTheSessionNameHasTheDisplayName(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.runningAdhoc("")
	if got := e.daemon.starts()[0].body["sessionName"]; got != "Ad hoc 1" {
		t.Fatalf("started as %v", got)
	}
	one, two := workItem("201", "READY"), workItem("202", "READY")
	e.holds(a, one, two)
	e.assigned(one, nil, &a)
	one.Status = "DONE"
	e.holds(a, one, two)
	e.transitioned(one, "VERIFIED")
	e.namesTold("0/2 Ad hoc 1", "1/2 Ad hoc 1")
}

// The number of a removed agent may be another one's; an item in the title stays.
func TestARemovedAgentsSessionNameHasNoNumber(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	removed := func(title string, items ...agents.WorkItem) (agents.AdhocAgent, string) {
		t.Helper()
		a := e.runningAdhoc("")
		if len(items) > 0 {
			e.holds(a, items...)
			e.assigned(items[0], nil, &a)
		}
		id := uuid.MustParse(a.AgentID)
		if got, err := e.svc.Get(ctx, id); err != nil || got.SessionName != title {
			t.Fatalf("active: %q %v, want %q", got.SessionName, err, title)
		}
		told := len(e.daemon.callsTo(http.MethodPost, sessionNamePath))
		if _, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), a.AgentID, true, "alice"); err != nil {
			t.Fatal(err)
		}
		e.idle()
		if n := len(e.daemon.callsTo(http.MethodPost, sessionNamePath)); n != told {
			t.Fatalf("the daemon was told a name for the removal")
		}
		got, err := e.svc.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return a, got.SessionName
	}
	if a, got := removed("Ad hoc 1"); got != a.Name {
		t.Errorf("without items: %q", got)
	}
	if a, got := removed("1/3 Ad hoc 1", workItem("201", "READY"), workItem("202", "READY"), workItem("203", "DONE")); got != "1/3 "+a.Name {
		t.Errorf("with items: %q", got)
	}
	if a, got := removed("0/1 Ad hoc 1", workItem("204", "READY")); got != "0/1 "+a.Name {
		t.Errorf("with one item: %q", got)
	} else {
		// Historical pre-qits-6107 removed rows whose session_name named an item stay untouched.
		e.exec(`update agent_worktree set session_name = $2 where id = $1`, a.AgentID, "0/1 qits-204 Item 204")
		if historic, err := e.svc.Get(ctx, uuid.MustParse(a.AgentID)); err != nil || historic.SessionName != "0/1 qits-204 Item 204" {
			t.Errorf("historical item-titled removed row: %q %v", historic.SessionName, err)
		}
	}
}
