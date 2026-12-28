package agents_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
)

// workerHolds has qits-projects say that the worker holds these items and no other.
func (e *env) workerHolds(w agents.Worker, items ...agents.WorkItem) {
	held := []agents.WorkItem{}
	for _, i := range items {
		i.Assignee, i.AssigneeType, i.AssigneeID = ptr(w.Name), ptr("AGENT"), ptr(w.ID)
		held = append(held, i)
	}
	e.projects.set(func(f *fakeProjects) { f.held = map[string][]agents.WorkItem{w.ID: held} })
}

func TestAWorkersSessionNameBeginsWithTheCounter(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	if got := e.daemon.starts()[0].body["sessionName"]; got != w.Name {
		t.Fatalf("started as %v", got)
	}
	e.namesTold() // the start said it
	as := &agents.AdhocAgent{AgentID: w.ID, Name: w.Name}

	one, two := workItem("201", "READY"), workItem("202", "READY")
	e.workerHolds(w, one)
	e.assigned(one, nil, as)
	e.workerHolds(w, one, two)
	e.assigned(two, nil, as)
	want := []string{"0/1 " + w.Name, "0/2 " + w.Name}
	e.namesTold(want...)

	one.Status = "VERIFIED"
	e.workerHolds(w, one, two)
	e.transitioned(one, "IMPLEMENTED") // one is left, and the counter stays
	two.Status = "DONE"
	e.workerHolds(w, one, two)
	e.transitioned(two, "VERIFIED")
	want = append(want, "1/2 "+w.Name, "2/2 "+w.Name)
	e.namesTold(want...)

	e.workerHolds(w, one)
	e.assigned(two, as, nil)
	e.workerHolds(w)
	e.assigned(one, as, nil)
	want = append(want, "1/1 "+w.Name, w.Name)
	e.namesTold(want...)
	if n := len(e.daemon.starts()); n != 1 {
		t.Fatalf("%d starts", n)
	}

	// An event was missed, and then the daemon is a new one.
	e.workerHolds(w, one)
	e.svc.ReconcileStandingAgents(context.Background())
	e.idle()
	e.pass()
	want = append(want, "1/1 "+w.Name)
	e.namesTold(want...)
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.idle()
	e.pass()
	e.namesTold(want...) // the start that attaches to the worker again says it
	if starts := e.daemon.starts(); len(starts) != 2 || starts[1].body["sessionName"] != "1/1 "+w.Name {
		t.Fatalf("starts %+v", starts)
	}
}

// Its name alone makes no item a worker's, as everywhere (heldBy).
func TestAWorkersNameAloneIsNotCounted(t *testing.T) {
	e := newWorkers(t)
	w, _ := e.atWork()
	one := workItem("201", "READY")
	e.projects.set(func(f *fakeProjects) { f.assigned = map[string][]agents.WorkItem{w.Name: {one}} })
	e.svc.ReconcileStandingAgents(context.Background())
	e.idle()
	e.pass()
	if got := e.row(w.ID).SessionName; got == nil || *got != w.Name {
		t.Fatalf("called %v", got)
	}
}
