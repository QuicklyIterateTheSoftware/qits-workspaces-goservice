package agents_test

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// qits-4820: an agent sets its item VERIFIED inside its own turn. It is not
// OBSOLETE before that turn is over and it heard what waits for it.

// noNews is the Branches port: whether a branch holds nothing new.
type noNews struct{ atomic.Bool }

func (n *noNews) HoldsNothingBeyond(context.Context, string, string, string) (bool, bool) {
	return n.Load(), true
}

func (k *talk) status(status string) {
	k.t.Helper()
	if _, err := k.svc.MarkEntity(context.Background(), "w-talk", agents.Facts{Status: &status}, nil, nil); err != nil {
		k.t.Fatal(err)
	}
	k.idle()
}

func (k *talk) released() agents.Resolution {
	k.t.Helper()
	r, err := k.svc.ResolveReleasedBranch(context.Background(), repoID, "ticket/w-talk", ptr("v1"), nil)
	if err != nil || !r.Resolved {
		k.t.Fatalf("%+v %v", r, err)
	}
	k.idle()
	return r
}

func (k *talk) wantState(state, when string) {
	k.t.Helper()
	k.pass()
	if got := k.row(k.id).State; got != state {
		k.t.Fatalf("%s: the agent is %s, want %s", when, got, state)
	}
}

// wantDone: the agent was made OBSOLETE, and may be removed by now, idle for long.
func (k *talk) wantDone() {
	k.t.Helper()
	if n := len(k.payloads(agents.EventObsolete)); n != 1 {
		k.t.Fatalf("%d AgentObsolete, the agent is %s", n, k.row(k.id).State)
	}
}

func (k *talk) view() agents.Agent {
	k.t.Helper()
	v, err := k.svc.Get(context.Background(), uuid.MustParse(k.id))
	if err != nil {
		k.t.Fatal(err)
	}
	return v
}

// The order of 2026-12-23 (qits-4802): VERIFIED in the agent's own turn, the news of a failed
// build, the turn's end, the message heard, its turn, idle.
func TestAnAgentThatStillWorksIsObsoleteOnlyOnceItIsDone(t *testing.T) {
	for name, verified := range map[string]func(k *talk){
		"released, then verified": func(k *talk) { k.released(); k.status("VERIFIED") },
		"verified, then released": func(k *talk) {
			k.status("VERIFIED")
			if r := k.released(); len(r.AgentIds) != 0 {
				k.t.Fatalf("made obsolete in its turn: %+v", r)
			}
		},
		"nothing to release": func(k *talk) { k.branches.Store(true); k.status("VERIFIED") },
	} {
		t.Run(name, func(t *testing.T) {
			k := newTalk(t, false)
			verified(k)
			k.wantState(apigen.AgentStateActive.String(), "in the turn that set VERIFIED")
			if enum.Or(k.view().MessageUnheard) {
				t.Fatal("no message waits")
			}

			k.h.set(func(h *harness) { h.state = "TYPED" })
			k.delivered(map[string]any{"branch": "ticket/w-talk", "step": "FAILED", "failure": "CI", "foldSha": "abc"})
			if v := k.view(); !enum.Or(v.MessageUnheard) || v.WaitingOn != nil {
				t.Fatalf("a message waits while it works: unheard %v, waiting on %v", v.MessageUnheard, v.WaitingOn)
			}
			k.on("Stop")
			k.wantState(apigen.AgentStateActive.String(), "idle with a message to hear")
			if v := k.view(); !enum.Or(v.MessageUnheard) || !strings.HasPrefix(deref(v.WaitingOn), "the platform's message") {
				t.Fatalf("unheard %v, waiting on %v", v.MessageUnheard, v.WaitingOn)
			}

			k.h.set(func(h *harness) { h.state = "" })
			k.wantState(apigen.AgentStateActive.String(), "the message is heard and its prompt's frame still to come")
			k.wantPending("")
			if enum.Or(k.view().MessageUnheard) {
				t.Fatal("the message is heard")
			}
			k.on("UserPromptSubmit")
			k.wantState(apigen.AgentStateActive.String(), "in the message's turn")
			if n := len(k.payloads(agents.EventObsolete)); n != 0 {
				t.Fatalf("%d AgentObsolete too early", n)
			}

			k.on("Stop") // its frame kicks the pass that marks it
			if k.row(k.id).State != apigen.AgentStateObsolete.String() {
				t.Fatal("done, and not obsolete")
			}
			k.pass()
			if o := k.payloads(agents.EventObsolete); len(o) != 1 || o[0]["agentId"] != k.id {
				t.Fatalf("AgentObsolete %v", o)
			}
		})
	}
}

func TestADroppedItemsAgentIsObsoleteWhileItWorks(t *testing.T) {
	for name, drop := range map[string]func(k *talk){
		"dropped": func(k *talk) { k.status("DROPPED") },
		"dropped, then released": func(k *talk) {
			k.setAgent(k.id, func(a *store.AgentWorktree) { a.EntityStatus = ptr("DROPPED") })
			if r := k.released(); !slices.Equal(r.AgentIds, []string{k.id}) {
				k.t.Fatalf("%+v", r)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			k := newTalk(t, false)
			k.deliver("more")
			drop(k)
			k.wantState(apigen.AgentStateObsolete.String(), "dropped in its turn, with a message to hear")
		})
	}
}

// Nothing keeps such an agent ACTIVE for ever.
func TestAnAgentThatOnlySeemsToWorkIsObsolete(t *testing.T) {
	verified := func(t *testing.T) *talk {
		k := newTalk(t, false)
		k.released()
		k.status("VERIFIED")
		k.wantState(apigen.AgentStateActive.String(), "in its turn")
		return k
	}
	t.Run("a harness that hangs as BUSY", func(t *testing.T) {
		k := verified(t)
		k.later(23 * time.Hour)
		k.wantState(apigen.AgentStateActive.String(), "a long turn")
		k.later(2 * time.Hour)
		k.wantState(apigen.AgentStateObsolete.String(), "a day without a sign")
	})
	t.Run("a message its session never takes", func(t *testing.T) {
		k := verified(t)
		k.h.set(func(h *harness) { h.state = "HELD" })
		k.deliver("more")
		k.on("Stop")
		k.later(23 * time.Hour)
		k.wantState(apigen.AgentStateActive.String(), "not heard yet")
		k.later(2 * time.Hour)
		k.wantState(apigen.AgentStateObsolete.String(), "never heard")
		k.wantPending("<q.n>more</q.n>")
	})
	t.Run("a message heard with no turn", func(t *testing.T) {
		k := verified(t)
		k.on("UserPromptSubmit")
		k.h.set(func(h *harness) { h.state = "TYPED" })
		k.deliver("more")
		k.on("Stop")
		k.h.set(func(h *harness) { h.state = "" })
		k.wantState(apigen.AgentStateActive.String(), "heard, and no frame yet")
		k.later(66 * time.Minute)
		k.pass()
		k.wantDone()
	})
	t.Run("stopped with a message", func(t *testing.T) {
		k := verified(t)
		k.setAgent(k.id, func(a *store.AgentWorktree) {
			a.RunState, a.PendingText = apigen.AgentRunStateStopped.String(), ptr("more")
		})
		k.wantState(apigen.AgentStateObsolete.String(), "it hears nothing until somebody starts it")
	})
	for name, runtime := range map[string]string{"a stopped workspace": apigen.WorkspaceRuntimeStatusStopped.String(), "a failed workspace": apigen.WorkspaceRuntimeStatusFailed.String()} {
		t.Run(name, func(t *testing.T) {
			k := verified(t)
			k.setWorkspace(k.slot, func(w *store.Workspace) { w.RuntimeStatus, w.LeaseID = runtime, nil })
			k.daemon.setLive(k.slot, false)
			k.svc.Listener().DaemonDisconnected(k.slot)
			k.wantState(apigen.AgentStateObsolete.String(), "its turn ended with its container")
		})
	}
}

// A new service knows no activity until the daemon said it again.
func TestAReplacedServiceDoesNotTakeAWorkingAgentForDone(t *testing.T) {
	replaced := func(t *testing.T) *talk {
		k := newTalk(t, false)
		k.released()
		k.status("VERIFIED")
		k.daemon.setLive(k.slot, false)
		k.replaced("2026.1222.221838", "", time.Time{})
		k.wantState(apigen.AgentStateActive.String(), "its daemon is not back yet")
		k.daemon.setLive(k.slot, true)
		k.wantState(apigen.AgentStateActive.String(), "its daemon is back and has said nothing yet")
		return k
	}
	t.Run("it works", func(t *testing.T) {
		k := replaced(t)
		k.on("UserPromptSubmit")
		k.later(2 * time.Minute)
		k.wantState(apigen.AgentStateActive.String(), "the replayed frame says it works")
		k.on("Stop")
		k.wantState(apigen.AgentStateObsolete.String(), "done")
	})
	t.Run("its daemon knows of no turn", func(t *testing.T) {
		k := replaced(t)
		k.later(2 * time.Minute)
		k.pass()
		k.wantDone()
	})
}
