package contracts_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// The events this service publishes (qits-5244), which the listeners of other services build
// their pacts of: those a recorded request publishes, and the scenarios below for those no
// request does. Between them they hold every field a listener reads. Two that qits-projects
// looks for are never in a payload: occurredAt, which is the frame's, and AgentObsolete's reason
// and discardedBy, which only AgentRemoved has.

// TestGoldenEvents holds the published events to golden-masters/. TestGoldenMasters holds the
// answers.
func TestGoldenEvents(t *testing.T) {
	contracts.CheckGoldenMasters(t, golden(t, newFront(t)))
}

// golden is how the golden masters are replayed for the events they publish: by
// TestGoldenEvents, and by TestConsumerPacts for a consumer that reads one.
func golden(t *testing.T, p *front) contracts.GoldenOptions {
	return contracts.GoldenOptions{
		BaseURL:              p.url,
		AnswersHeldElsewhere: true,
		Prepare:              p.prepare,
		Setup: func(t *testing.T, state string) map[string]any {
			params, err := p.setUp(t, state)
			if err != nil {
				t.Fatal(err)
			}
			// The recorded header is sent as the state has it, so the state hands over the bearer
			// itself and not its fixed name.
			if _, ok := params["authorization"]; ok {
				params["authorization"] = "Bearer " + p.projectAgent
			}
			return params
		},
		PublishedEvents: func() []contracts.PublishedEvent {
			b := p.current.Load() // each state has a bus of its own
			if b == nil {
				return nil
			}
			var out []contracts.PublishedEvent
			for _, e := range b.life.Bus.Take() {
				out = append(out, contracts.PublishedEvent{Name: e.Name, Payload: e.Payload})
			}
			return out
		},
		Scenarios: scenarios(t, p),
	}
}

// The ids of what the scenarios are told by other services.
const (
	threadID       = "00000000-0000-4000-8000-0000000000e3"
	commentID      = "00000000-0000-4000-8000-0000000000e4"
	matchedEventID = "00000000-0000-4000-8000-0000000000e5"
)

// scenarios are the recordings of the events no request publishes.
func scenarios(t *testing.T, p *front) []contracts.EventScenario {
	const released = "ReleaseRequestStateChanged"
	finalized := func(b *backend) publishing {
		return func(ctx context.Context) error {
			now := time.Now() // an event from before the wait does not match it
			_, err := b.deps.Waits.OnEvent(ctx, matchedEventID, released, &now, `{"releaseRequestId":"`+releaseRequestID+`","state":"FINALIZED"}`)
			return err
		}
	}
	return []contracts.EventScenario{
		// A comment on a branch that no agent works on.
		p.scenario(t, "thread-unattended", "a configured workspace image", func(_ testing.TB, b *backend) publishing {
			return func(ctx context.Context) error {
				for _, l := range b.agents.Listeners() {
					if l.ConsumerID == agents.ThreadNoticesID {
						return l.Handle(ctx, nil, eventstream.Frame{ID: matchedEventID, Name: agents.NameThreadCommented, OccurredAt: time.Now(),
							Payload: `{"projectId":"` + projectID + `","projectSlug":"contract-qits"` +
								`,"releaseRequestQualifiedId":"` + releaseRequestQualified + `","threadId":"` + threadID + `","commentId":"` + commentID +
								`","revision":1,"first":true,"author":"a-person","startedBy":"a-person","anchorBranches":[{"branch":"ticket/` + entity +
								`","addedBy":"a-person","workQualifiedId":"` + entity + `"}]}`})
					}
				}
				return errors.New("no listener hears the review threads")
			}
		}, agents.NameThreadUnattended),

		// The waits: a desk's and an agent's matched by the event they wait for, an agent's past
		// its time, and one whose request was withdrawn, the only close that says a label and a
		// reason.
		p.scenario(t, "desk-wait-matched", "a project desk with an open wait", func(t testing.TB, b *backend) publishing {
			// The state's row has no subject, and the recording needs one (qits-5450).
			b.exec(t, `update agent_wait set subject_kind = $1, subject_ref = $2, subject_qualified_id = $3 where id = $4`,
				apigen.WaitSubjectKindReleaseRequest.String(), releaseRequestID, releaseRequestQualified, deskWaitID)
			return finalized(b)
		}, waits.NameDeskWaitClosed),
		p.scenario(t, "agent-wait-matched", "an agent with an open wait", func(_ testing.TB, b *backend) publishing {
			return finalized(b)
		}, waits.NameAgentWaitClosed),
		p.scenario(t, "agent-wait-timed-out", "an agent with an open wait", func(t testing.TB, b *backend) publishing {
			b.exec(t, `update agent_wait set expires_at = now() - interval '1 minute'`)
			return func(ctx context.Context) error { b.deps.Waits.Sweep(ctx); return nil }
		}, waits.NameAgentWaitClosed),
		p.scenario(t, "agent-wait-broken", "an agent in the middle of a turn", func(t testing.TB, b *backend) publishing {
			b.knowsTheTicket()
			kind := apigen.WaitSubjectKindReleaseRequest.String()
			b.wait(t, agentWait{id: openWaitID, agent: agentActive, label: "release request " + releaseRequestQualified + " to end",
				event: released, path: "releaseRequestQualifiedId", ref: releaseRequestQualified, kind: kind,
				targets: `["FINALIZED","REJECTED"]`, created: time.Now().Add(-time.Hour), qualified: ptr(releaseRequestQualified)})
			b.lookups.add(kind, releaseRequestQualified, waits.Resolved{SubjectQualifiedID: releaseRequestQualified,
				State: "WITHDRAWN", StateAt: &subjectStateAt})
			return func(ctx context.Context) error { b.deps.Waits.ResolveUnresolved(ctx); return nil }
		}, waits.NameAgentWaitClosed),

		// The end of a turn, of an item's agent and of a desk, which holds no item: that is how
		// qits-projects knows a desk's.
		p.scenario(t, "agent-idle", "an agent in the middle of a turn", func(t testing.TB, b *backend) publishing {
			b.knowsTheTicket()
			return b.turnEnds(t)
		}, agents.EventActivityChanged),
		p.scenario(t, "desk-idle", "a project with a running desk", func(t testing.TB, b *backend) publishing {
			return b.turnEnds(t)
		}, agents.EventActivityChanged),

		// Nobody answers a dialog of an item's agent, and of a desk, which holds no item but has a
		// name (qits-5596).
		p.scenario(t, "agent-dialog-open", "an agent in the middle of a turn", func(t testing.TB, b *backend) publishing {
			b.knowsTheTicket()
			return b.dialogStays()
		}, agents.EventAttentionChanged),
		p.scenario(t, "desk-dialog-open", "a project with a running desk", func(t testing.TB, b *backend) publishing {
			return b.dialogStays()
		}, agents.EventAttentionChanged),

		// The scheduler's pass finds the item dropped, and the agent gone from its daemon. Its
		// AgentObsolete is built apart from the one resolveReleasedBranch publishes, and its
		// AgentRemoved names nobody who discarded it.
		p.scenario(t, "agent-of-a-dropped-item", "an agent in the middle of a turn", func(t testing.TB, b *backend) publishing {
			b.knowsTheTicket()
			b.change(t, agentActive, func(a *store.AgentWorktree) {
				a.EntityStatus, a.RunState = ptr("DROPPED"), apigen.AgentRunStateStopped.String()
				a.StartedWorkspaceID, a.LastActivityAt = a.WorkspaceID, ptr(time.Now().Add(-24*time.Hour))
			})
			b.daemon.empty = true
			return func(ctx context.Context) error { b.agents.Reconcile(ctx); return nil }
		}, agents.EventObsolete, agents.EventRemoved),
	}
}

// publishing is the step of the service a scenario records.
type publishing func(ctx context.Context) error

// scenario is one recording: in state, setUp answers the step that publishes, and what it
// publishes itself is forgotten. The step must publish each of names, since an empty recording
// would pass.
func (p *front) scenario(t *testing.T, name, state string, setUp func(t testing.TB, b *backend) publishing, names ...string) contracts.EventScenario {
	return contracts.EventScenario{Name: name, Run: func(ctx context.Context) (err error) {
		// A scenario is given no testing.T, and t is not the test that runs it: what fails the
		// set-up is the scenario's error instead.
		t := scenarioT{TB: t}
		defer func() {
			switch r := recover().(type) {
			case nil:
			case setUpFailed:
				err = r.error
			default:
				panic(r)
			}
		}()
		if _, err := p.setUp(t, state); err != nil {
			return err
		}
		b := p.current.Load()
		publish := setUp(t, b)
		b.life.Bus.Take()
		if err := publish(ctx); err != nil {
			return err
		}
		var published []string
		for _, e := range b.life.Bus.Snapshot() {
			published = append(published, e.Name)
		}
		for _, want := range names {
			if !slices.Contains(published, want) {
				return fmt.Errorf("the scenario %s published %v, and no %s", name, published, want)
			}
		}
		return nil
	}}
}

// scenarioT fails a scenario's set-up by a panic that scenario turns into its error.
type scenarioT struct{ testing.TB }

type setUpFailed struct{ error }

func (scenarioT) Helper()                   {}
func (scenarioT) Fatal(args ...any)         { panic(setUpFailed{errors.New(fmt.Sprint(args...))}) }
func (scenarioT) Fatalf(f string, a ...any) { panic(setUpFailed{fmt.Errorf(f, a...)}) }

// turnEnds runs the scheduler until it rests, so that what its first pass does is no part of the
// recording, and answers the daemon's frame that agentActive's turn ended.
func (b *backend) turnEnds(t testing.TB) publishing {
	const patience = 30 * time.Second
	run, cancel := context.WithCancel(context.Background())
	stop := func() { cancel(); b.agents.Wait() }
	b.agents.Run(run)
	if !b.agents.AwaitIdle(patience) {
		stop()
		t.Fatal("the scheduler's first pass did not end")
	}
	return func(context.Context) error {
		defer stop()
		b.agents.Listener().DaemonFrame(b.rowIDs[0], daemonproto.AgentActivity{AgentID: ptr(agentActive), CommandID: ptr("contract-command-1"),
			SessionID: ptr(sessionID), State: ptr(apigen.AgentActivityStateIdle.String()), HookEvent: ptr("Stop"), AwaitingInput: ptr(true),
			At: time.Now().UnixMilli()})
		if !b.agents.AwaitIdle(patience) {
			return errors.New("the end of the turn was not dealt with")
		}
		return nil
	}
}

// dialogStays is the frame of a turn beside a dialog that is open for long, and the evaluation after it.
// The reason says the time of day, which nothing freezes, so that is fixed.
func (b *backend) dialogStays() publishing {
	return func(ctx context.Context) error {
		b.agents.Listener().DaemonFrame(b.rowIDs[0], daemonproto.AgentActivity{AgentID: ptr(agentActive), CommandID: ptr("contract-command-1"),
			SessionID: ptr(sessionID), State: ptr(apigen.AgentActivityStateBusy.String()), HookEvent: ptr("UserPromptSubmit"), AwaitingInput: ptr(false),
			At: time.Now().UnixMilli(), DialogSince: ptr(subjectStateAt.UnixMilli())})
		b.agents.ReevaluateAll(ctx)
		return nil
	}
}
