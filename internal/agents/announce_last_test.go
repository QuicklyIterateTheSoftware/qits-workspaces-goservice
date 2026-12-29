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
	blocking string // the agent to look at when its item is blocked
	seen     []seenAtOnce
}

type seenAtOnce struct {
	agent store.AgentWorktree
	err   error
}

func (b *lookingBus) Publish(ctx context.Context, ev eventstream.Event) (string, error) {
	if ev.Name == b.name {
		b.look(ev.Payload.(*agents.Requeued).AgentID)
	}
	return b.Bus.Publish(ctx, ev)
}

func (b *lookingBus) look(id string) {
	var s seenAtOnce
	s.agent, s.err = b.q.GetAgent(context.Background(), uuid.MustParse(id))
	b.seen = append(b.seen, s)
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
type contextProjects struct {
	agents.Projects
	b *lookingBus
}

func (p contextProjects) Block(ctx context.Context, workID, reason string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if p.b.blocking != "" {
		p.b.look(p.b.blocking)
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
		b.Bus = s.Bus.(*testkit.Bus)
		b.q = store.New(s.DB)
		s.Bus, s.Projects = b, contextProjects{s.Projects, b}
		s.Log = slog.New(endingAt{Handler: slog.NewTextHandler(io.Discard, nil), said: said, end: end})
	}, change...)
	return e, b, ctx
}

// qits-5571: who is woken by the block that failed starts put on the item reads the stop and its reason at once.
func TestAnItemIsBlockedForFailedStartsAfterTheAgentsReason(t *testing.T) {
	for name, said := range map[string]string{
		"at once":                      "",
		"while the service is stopped": "an agent is STOPPED after provision failures in a row",
	} {
		t.Run(name, func(t *testing.T) {
			e, b, ctx := lookingEnv(t, "", said, func(c *configAgents) { c.ProvisionFailureLimit = 1 })
			d := e.dispatch("w-announced-last", "go")
			b.blocking = d.Agent.AgentID
			e.fails(*d.Agent.WorkspaceRowID, "the image could not be pulled")
			e.leaseWaits()
			e.idle()
			e.svc.Reconcile(ctx)
			if (said != "") != (ctx.Err() != nil) {
				t.Fatalf("the service ended: %v", ctx.Err())
			}
			if len(b.seen) != 1 || b.seen[0].err != nil {
				t.Fatalf("the block found %+v", b.seen)
			}
			got := b.seen[0].agent
			if got.RunState != apigen.AgentRunStateStopped.String() || got.StartRefusal == nil ||
				!strings.Contains(*got.StartRefusal, "the image could not be pulled") {
				t.Fatalf("the reader finds %s with the reason %v", got.RunState, deref(got.StartRefusal))
			}
			if blocks := e.projects.blocked(); len(blocks) != 1 || !strings.HasPrefix(blocks[0], "w-announced-last: ") {
				t.Fatalf("the blocks %v", blocks)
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
