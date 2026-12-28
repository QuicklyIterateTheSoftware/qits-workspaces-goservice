package agents_test

import (
	"context"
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
	shown(e.adhoc("adhoc-teal-owl"), "adhoc-teal-owl") // a person chose it
	shown(e.adhoc("", func(r *agents.AdhocRequest) { r.ProjectID, r.Leader = "ledger", alice }), "Ad hoc 2")
	if one.WrapperBranch != "external/"+one.Name {
		t.Fatalf("branch %s of %s", one.WrapperBranch, one.Name)
	}

	if _, err := e.svc.StopAdhoc(ctx, alice, one.AgentID, "", "alice"); err != nil {
		t.Fatal(err)
	}
	shown(e.adhoc(""), "Ad hoc 3")
	shown(one, "Ad hoc 1")
	if _, err := e.svc.RemoveAdhoc(ctx, alice, one.AgentID, true, "alice"); err != nil {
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
			a, err := e.svc.CreateAdhoc(context.Background(), agents.AdhocRequest{Leader: alice, By: "alice", ProjectID: "qits"})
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
	e.namesTold("0/2 Ad hoc 1", "1/2 qits-202 Item 202")
}
