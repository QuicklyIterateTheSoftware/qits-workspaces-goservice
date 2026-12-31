package lifecycle_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A project's agent that asks for a new container of its own workspace (qits-5215).

// answers makes the daemon answer each agent's cleanup check so.
func answers(e *lt.Env, checks map[uuid.UUID]lifecycle.CleanupCheck) {
	e.Daemons.Answers = map[string]lifecycle.CleanupAnswer{}
	for id, c := range checks {
		e.Daemons.Answers[id.String()] = lifecycle.CleanupAnswer{Found: true, Check: c}
	}
}

func notAsked(t *testing.T, e *lt.Env, id int64) {
	t.Helper()
	if w := row(t, e, id); w.RecreateRequestedAt != nil || w.RecreateRequestedBy != nil {
		t.Fatalf("a request is recorded: %v by %v", w.RecreateRequestedAt, str(w.RecreateRequestedBy))
	}
}

func TestAnAgentsRecreateOfItsOwnWorkspaceIsRecorded(t *testing.T) {
	for name, busy := range map[string]bool{"in its turn": true, "reads as idle": false} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			desk, subject := e.ProjectAgent(t, w.ID, "desk")
			builder, _ := e.ProjectAgent(t, w.ID, "ui-builder")
			check := lifecycle.CleanupCheck{Clean: true, Busy: busy}
			answers(e, map[uuid.UUID]lifecycle.CleanupCheck{desk: check, builder: check})
			now := time.Now()
			lifecycle.SetClock(e.Service, func() time.Time { return now })

			first, err := e.Service.Recreate(ctx, w.ID, subject, "the desk")
			if err != nil || first.ProcessID != "" || first.RequestedAt == nil || first.RequestedAt.Sub(now).Abs() > time.Millisecond {
				t.Fatalf("%+v %v", first, err)
			}
			now = now.Add(time.Minute)
			again, err := e.Service.Recreate(ctx, w.ID, subject, "somebody")
			if err != nil || again.ProcessID != "" || again.RequestedAt == nil || !again.RequestedAt.Equal(*first.RequestedAt) {
				t.Fatalf("asked again: %+v %v", again, err)
			}
			got := row(t, e, w.ID)
			if got.RecreateRequestedAt == nil || !got.RecreateRequestedAt.Equal(*first.RequestedAt) || str(got.RecreateRequestedBy) != "the desk" ||
				got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || got.ContainerID == nil || *got.ContainerID != *w.ContainerID {
				t.Fatalf("row: %+v", got)
			}
			if shown, err := e.Service.Get(ctx, w.ID); err != nil || shown.RecreateRequestedAt == nil || !shown.RecreateRequestedAt.Equal(*first.RequestedAt) {
				t.Fatalf("shown: %+v %v", shown, err)
			}
			puts := len(e.Nodes.WorkspacePuts())
			e.Nodes.Snapshot(func(n *lt.NodesControl) {
				if len(n.Stops) != 0 || slices.Contains(n.GiveUps, w.ContainerID.String()) || puts != 1 {
					t.Fatalf("stops %v, give-ups %v, puts %d", n.Stops, n.GiveUps, puts)
				}
			})
		})
	}
}

func TestAnAgentsRecreateOfItsOwnWorkspaceStillGuardsTheWork(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	desk, subject := e.ProjectAgent(t, w.ID, "desk")
	builder, _ := e.ProjectAgent(t, w.ID, "ui-builder")
	// Busy as well: the work is what counts.
	answers(e, map[uuid.UUID]lifecycle.CleanupCheck{desk: {Clean: true, Busy: true}, builder: {Busy: true, Dirty: []string{"invoices"}}})
	_, err := e.Service.Recreate(ctx, w.ID, subject, "desk")
	if r := refusal(t, err, 400, "AGENT_HAS_LEFTOVER_WORK"); !strings.Contains(r.Message, "standing agent ui-builder: uncommitted changes in invoices") {
		t.Fatalf("message %q", r.Message)
	}
	notAsked(t, e, w.ID)
	e.Daemons.Disconnect(w.ID)
	_, err = e.Service.Recreate(ctx, w.ID, subject, "desk")
	refusal(t, err, 400, "AGENT_DAEMON_UNREACHABLE")
	notAsked(t, e, w.ID)
}

// Everybody else is refused at once while an agent there is busy.
func TestARecreateFromOutsideIsRefusedWhileAnAgentIsBusy(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	desk, _ := e.ProjectAgent(t, w.ID, "desk")
	_, elsewhere := e.ProjectAgent(t, slot(t, e).ID, "desk-of-another")
	// Placed there, but the scheduler carries out only what a project's agent asks for.
	worker := agentOn(t, e, w.ID, true)
	if _, err := e.Service.DB.Exec(ctx, "update agent_worktree set commissioned_token_subject = 'tok-worker' where id = $1", worker); err != nil {
		t.Fatal(err)
	}
	answers(e, map[uuid.UUID]lifecycle.CleanupCheck{desk: {Clean: true, Busy: true}})
	for name, subject := range map[string]string{"nobody": "", "a person": "alice", "another workspace's agent": elsewhere, "a work item's agent": "tok-worker"} {
		_, err := e.Service.Recreate(ctx, w.ID, subject, name)
		if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != 400 || r.Code != "AGENT_BUSY" {
			t.Errorf("%s: %v", name, err)
		}
	}
	notAsked(t, e, w.ID)
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if len(n.Stops) != 0 || slices.Contains(n.GiveUps, w.ContainerID.String()) {
			t.Fatalf("stops %v, give-ups %v", n.Stops, n.GiveUps)
		}
	})
	// At rest, the old path serves the work item's agent at once.
	answers(e, nil)
	if done, err := e.Service.Recreate(ctx, w.ID, "tok-worker", "worker"); err != nil || done.ProcessID == "" || done.RequestedAt != nil {
		t.Fatalf("%+v %v", done, err)
	}
}

func TestTheRefusalSaysWhatRuns(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	checks, works := map[uuid.UUID]lifecycle.CleanupCheck{}, map[uuid.UUID]lifecycle.Work{}
	for name, work := range map[string]lifecycle.Work{"desk": lifecycle.WorkTurn, "ui-builder": lifecycle.WorkBackground, "mole": lifecycle.WorkUnknown} {
		id, _ := e.ProjectAgent(t, w.ID, name)
		checks[id], works[id] = lifecycle.CleanupCheck{Clean: true, Busy: true}, work
	}
	answers(e, checks)
	e.Agents.Read(func(a *lt.Agents) { a.Works = works })
	_, err := e.Service.Recreate(ctx, w.ID, "alice", "alice")
	r := refusal(t, err, 400, "AGENT_BUSY")
	for _, want := range []string{
		"Cannot recreate workspace '" + w.WorkspaceID + "': ",
		"standing agent desk is in a turn",
		"standing agent ui-builder has background work running (a subagent, a monitor or a background shell)",
		"standing agent mole is busy (a turn or background work)",
		". Wait for it to finish first.",
	} {
		if strings.Count(r.Message, want) != 1 {
			t.Errorf("%q is not in %q", want, r.Message)
		}
	}
}

// Whatever ends the container clears the request, with the row it writes: it is carried out once.
func TestARequestedRecreateGoesWithTheContainer(t *testing.T) {
	containerIs := func(state string) func(*lt.Env, store.Workspace) error {
		return func(e *lt.Env, w store.Workspace) error {
			e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = state })
			e.Service.ReconcileContainers(ctx)
			return nil
		}
	}
	for name, end := range map[string]func(e *lt.Env, w store.Workspace) error{
		"stop":   func(e *lt.Env, w store.Workspace) error { return e.Service.Stop(ctx, w.ID, "alice") },
		"delete": func(e *lt.Env, w store.Workspace) error { return e.Service.Delete(ctx, w.ID, "alice") },
		"recreate": func(e *lt.Env, w store.Workspace) error {
			_, err := e.Service.Recreate(ctx, w.ID, "", "alice")
			return err
		},
		"discard": func(e *lt.Env, w store.Workspace) error { return e.Service.Discard(ctx, w.ID, "") },
		"exited":  containerIs(nodescontrol.StateExited),
		"failed":  containerIs(nodescontrol.StateFailed),
		"forgotten": func(e *lt.Env, w store.Workspace) error {
			e.Nodes.Forget(w.ContainerID.String())
			e.Service.ReconcileContainers(ctx)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			_, subject := e.ProjectAgent(t, w.ID, "desk")
			if _, err := e.Service.Recreate(ctx, w.ID, subject, "desk"); err != nil {
				t.Fatal(err)
			}
			if err := end(e, w); err != nil {
				t.Fatal(err)
			}
			notAsked(t, e, w.ID)
		})
	}
	t.Run("a stop of a row with no container", func(t *testing.T) {
		e := onNodes(t, lt.NodeNas)
		w := slot(t, e)
		w.RuntimeStatus, w.RecreateRequestedAt = apigen.WorkspaceRuntimeStatusRunning.String(), new(time.Time)
		e.Row(t, w)
		if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
			t.Fatal(err)
		}
		notAsked(t, e, w.ID)
	})
}

// A stop that fails and every other write of the row keep the request.
func TestARequestedRecreateOutlivesOtherWrites(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	_, subject := e.ProjectAgent(t, w.ID, "desk")
	done, err := e.Service.Recreate(ctx, w.ID, subject, "desk")
	if err != nil {
		t.Fatal(err)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Away = true })
	if err := e.Service.Stop(ctx, w.ID, "alice"); err == nil {
		t.Fatal("the stop did not fail")
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Away = false })
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.OutOfMemory = true })
	e.Service.ReconcileContainers(ctx)
	cid := w.ContainerID.String()
	if _, err := q(e).UpdateWorkspaceNarrative(ctx, store.UpdateWorkspaceNarrativeParams{ID: w.ID, Preamble: &cid}); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.OomKills == nil || *got.OomKills != 1 {
		t.Fatalf("the OOM was not observed: %+v", got)
	}
	if got.RecreateRequestedAt == nil || !got.RecreateRequestedAt.Equal(*done.RequestedAt) || str(got.RecreateRequestedBy) != "desk" {
		t.Fatalf("row: %+v", got)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if len(n.Stops) != 0 {
			t.Fatalf("stops %v", n.Stops)
		}
	})
}

// A recreate from outside deletes all of the workspace, so work in its base clones and in the directories of agents that
// this service forgot refuses it too, once, however many agents are there (qits-5499).
func TestARecreateLooksForWorkInTheWholeWorkspace(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	desk, subject := e.ProjectAgent(t, w.ID, "desk")
	builder, _ := e.ProjectAgent(t, w.ID, "ui-builder")
	whole := func(c lifecycle.CleanupCheck) { // either of them can be asked first
		c.Whole = true
		e.Daemons.WholeAnswers = map[string]lifecycle.CleanupAnswer{}
		for _, id := range []uuid.UUID{desk, builder} {
			e.Daemons.WholeAnswers[id.String()] = lifecycle.CleanupAnswer{Found: true, Check: c}
		}
	}
	whole(lifecycle.CleanupCheck{Dirty: []string{"/workspace/base/nodes", "billing (agent " + desk.String() + ")", "billing (agent " + builder.String() + ")", "billing (agent gone)"},
		Unpushed: []lifecycle.Unpushed{{Repository: "/workspace/base/qits", Branch: "main", Commits: 2}}})
	_, err := e.Service.Recreate(ctx, w.ID, "alice", "alice")
	r := refusal(t, err, 400, "AGENT_HAS_LEFTOVER_WORK")
	if want := "— outside of them: uncommitted changes in /workspace/base/nodes, billing (agent gone); 2 unpushed commit(s) in /workspace/base/qits on main. "; !strings.Contains(r.Message, want) {
		t.Fatalf("message %q, want %q", r.Message, want)
	}

	// The desk's own only replaces the container: the base clones stay (qits-5215).
	if asked, err := e.Service.Recreate(ctx, w.ID, subject, "desk"); err != nil || asked.RequestedAt == nil {
		t.Fatalf("%+v %v", asked, err)
	}

	whole(lifecycle.CleanupCheck{Clean: true})
	log := logging(e)
	if done, err := e.Service.Recreate(ctx, w.ID, "alice", "alice"); err != nil || done.ProcessID == "" {
		t.Fatalf("a clean one: %+v %v", done, err)
	}
	if strings.Contains(log.String(), "qits-5499") {
		t.Fatalf("logged: %s", log)
	}
}

// A daemon from before the parameter answers as ever; the log says what nobody looked at.
func TestARecreateWithAnOlderDaemonIsServedAndSaidInTheLog(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	e.ProjectAgent(t, w.ID, "desk")
	e.ProjectAgent(t, w.ID, "ui-builder")
	log := logging(e)
	if done, err := e.Service.Recreate(ctx, w.ID, "alice", "alice"); err != nil || done.ProcessID == "" {
		t.Fatalf("%+v %v", done, err)
	}
	if n := strings.Count(log.String(), "the workspace's daemon is from before qits-5499"); n != 1 {
		t.Fatalf("said %d times: %s", n, log)
	}
}
