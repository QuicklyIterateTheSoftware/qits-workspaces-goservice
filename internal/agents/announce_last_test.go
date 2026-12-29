package agents_test

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// lookingBus is a reader that looks at the agent and at the blocks at once when an event named name is sent.
type lookingBus struct {
	*testkit.Bus
	name     string
	q        *store.Queries
	projects *fakeProjects
	seen     []seenAtOnce
}

type seenAtOnce struct {
	agent  store.AgentWorktree
	blocks []string
	err    error
}

func (b *lookingBus) Publish(ctx context.Context, ev eventstream.Event) (string, error) {
	if ev.Name == b.name {
		var id string
		switch p := ev.Payload.(type) {
		case *agents.Stopped:
			id = p.AgentID
		case *agents.Requeued:
			id = p.AgentID
		}
		var s seenAtOnce
		s.agent, s.err = b.q.GetAgent(context.Background(), uuid.MustParse(id))
		s.blocks = b.projects.blocked()
		b.seen = append(b.seen, s)
	}
	return b.Bus.Publish(ctx, ev)
}

// endingAt is a log that ends the service as soon as it has the message said.
type endingAt struct {
	slog.Handler
	said string
	end  *context.CancelFunc
}

func (h endingAt) Handle(ctx context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.said) && *h.end != nil {
		(*h.end)()
	}
	return h.Handler.Handle(ctx, r)
}

// contextProjects refuses to block for a caller that has ended, as an HTTP client does.
type contextProjects struct{ agents.Projects }

func (p contextProjects) Block(ctx context.Context, workID, reason string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return p.Projects.Block(ctx, workID, reason)
}

// lookingEnv is an env with a reader of the events named name. With said, the pass that is run with the context
// answered ends when that is logged: the service ends between the commit and the event.
func lookingEnv(t *testing.T, name, said string, change ...func(*configAgents)) (*env, *lookingBus, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	end := &cancel
	if said == "" {
		said, end = "\x00", new(context.CancelFunc)
	}
	b := &lookingBus{name: name}
	e := newEnvWith(t, func(s *agents.Service) {
		b.Bus, b.projects = s.Bus.(*testkit.Bus), s.Projects.(*fakeProjects)
		b.q = store.New(s.DB)
		s.Bus, s.Projects = b, contextProjects{s.Projects}
		s.Log = slog.New(endingAt{Handler: slog.NewTextHandler(io.Discard, nil), said: said, end: end})
	}, change...)
	return e, b, ctx
}

// qits-5571: who is woken by the AgentStopped of failed starts reads the reason and the block at once.
func TestAgentStoppedForFailuresIsSentAfterTheReasonAndTheBlock(t *testing.T) {
	for name, said := range map[string]string{
		"at once":                      "",
		"while the service is stopped": "an agent is STOPPED after provision failures in a row",
	} {
		t.Run(name, func(t *testing.T) {
			e, b, ctx := lookingEnv(t, agents.EventStopped, said, func(c *configAgents) { c.ProvisionFailureLimit = 1 })
			d := e.dispatch("w-announced-last", "go")
			e.fails(*d.Agent.WorkspaceRowID, "the image could not be pulled")
			e.leaseWaits()
			e.idle()
			e.svc.Reconcile(ctx)
			if (said != "") != (ctx.Err() != nil) {
				t.Fatalf("the service ended: %v", ctx.Err())
			}
			if len(b.seen) != 1 || b.seen[0].err != nil {
				t.Fatalf("AgentStopped seen %+v", b.seen)
			}
			got := b.seen[0]
			if got.agent.RunState != apigen.AgentRunStateStopped.String() || got.agent.StartRefusal == nil ||
				!strings.Contains(*got.agent.StartRefusal, "the image could not be pulled") {
				t.Fatalf("the reader finds %s with the reason %v", got.agent.RunState, deref(got.agent.StartRefusal))
			}
			if len(got.blocks) != 1 || !strings.HasPrefix(got.blocks[0], "w-announced-last: ") {
				t.Fatalf("the reader finds the blocks %v", got.blocks)
			}
		})
	}
}

// qits-5571: who is woken by an AgentRequeued reads on the agent the reason that the event says.
func TestAgentRequeuedIsSentAfterItsReason(t *testing.T) {
	for name, said := range map[string]string{
		"at once":                      "",
		"while the service is stopped": "an agent gives its failed workspace up",
	} {
		t.Run(name, func(t *testing.T) {
			e, b, ctx := lookingEnv(t, agents.EventRequeued, said)
			id, slot := e.requeued("w-requeued-last", cloneFailed)
			e.setWorkspace(slot, func(w *store.Workspace) {
				w.Node, w.RuntimeStatus, w.RuntimeError = ptr("lab"), apigen.WorkspaceRuntimeStatusStopped.String(), ptr("no space available")
			})
			e.leaseWaits()
			e.later(time.Hour)
			e.idle()
			e.svc.Reconcile(ctx)
			if (said != "") != (ctx.Err() != nil) {
				t.Fatalf("the service ended: %v", ctx.Err())
			}
			sent := e.payloads(agents.EventRequeued)
			if len(b.seen) != 2 || len(sent) != 2 {
				t.Fatalf("%d seen of %d AgentRequeued of %s", len(b.seen), len(sent), id)
			}
			for i, got := range b.seen {
				if got.err != nil || got.agent.StartRefusal == nil || *got.agent.StartRefusal != sent[i]["detail"] {
					t.Fatalf("AgentRequeued %d says %q, the reader finds %q (%v)", i, sent[i]["detail"], deref(got.agent.StartRefusal), got.err)
				}
			}
		})
	}
}
