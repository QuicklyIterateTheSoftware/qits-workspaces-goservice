package contracts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	githostgoldenmasters "qits.wohlben.eu/qits-githost-golden-masters"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-goservice-golden-masters"
	releasegoldenmasters "qits.wohlben.eu/qits-release-golden-masters"
	systemgoldenmasters "qits.wohlben.eu/qits-system-golden-masters"
	"qits.wohlben.eu/qits-system-golib/targetevents"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readableids"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// The message pacts of the durable listeners (qits-5245): per event a listener
// subscribes to, what its handler reads of the payload the provider recorded,
// handed to the service's real listener. Their handlers read and write the
// service's database, so they run over one backend (newBackend: the embedded
// Postgres, the lifecycle and the agent machinery with their fakes), built on
// the first message handed to one. The wait listener (waits.ListenerID) takes
// every event and has no pact: TestEveryCallHasAPact excludes it.

// listenerBackend is the backend the listeners' messages are handed to, built
// once, when the first message is.
type listenerBackend struct {
	t    *testing.T
	once sync.Once
	b    *backend
}

func (l *listenerBackend) get() *backend {
	l.once.Do(func() { l.b = newBackend(l.t, testkit.NewIdp(l.t), true) })
	return l.b
}

// listenerNamed is the listener of l with the consumer id.
func listenerNamed(t *testing.T, ls []eventstream.Listener, id string) eventstream.Listener {
	for _, l := range ls {
		if l.ConsumerID == id {
			return l
		}
	}
	t.Fatalf("no durable listener %s", id)
	return eventstream.Listener{}
}

// deliver hands the payload to the listener as the bus would: Selects first,
// then Handle. A listener that would not select the frame fails the message.
func deliver(ctx context.Context, l eventstream.Listener, name string, payload []byte) error {
	f := eventstream.Frame{ID: "contract-event", Name: name, Payload: string(payload)}
	if l.Selects != nil && !l.Selects(f) {
		return fmt.Errorf("the listener %s does not select the %s", l.ConsumerID, name)
	}
	return l.Handle(ctx, nil, f)
}

// systemListenersPact is what the lifecycle's listeners read of qits-system's
// TargetLeaseChanged (targetevents.LeaseChanged, then onLeaseChanged's lease)
// and TargetLoginChanged (onLoginChanged). The lease listener selects this
// service's WORKSPACE leases, so ownerApp and slotType are bound exactly.
func systemListenersPact(t *testing.T, lb *listenerBackend) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, systemgoldenmasters.FS, "qits-system-goservice")
	lease := func(ctx context.Context, payload []byte) error {
		return deliver(ctx, listenerNamed(t, lb.get().life.Service.Listeners(), lifecycle.LeaseListenerID), targetevents.NameTargetLeaseChanged, payload)
	}
	return gm.EventPact(t, "qits-workspaces-goservice",
		contracts.GoldenEvent{
			Event: targetevents.NameTargetLeaseChanged, Scenario: "lease-exited", Listener: lifecycle.LeaseListenerID,
			Consumes: []string{"leaseId", "ownerApp", "ownerRef", "slotType", "targetId", "state", "exitCode", "detail", "oomKills", "oomScope"},
			Exact:    []string{"ownerApp", "slotType"},
			Handle:   lease,
		},
		contracts.GoldenEvent{
			Event: targetevents.NameTargetLoginChanged, Scenario: "login-lost", Listener: lifecycle.LoginListenerID,
			Consumes: []string{"targetId", "targetName", "claude", "kimi", "agy", "checkedAt"},
			Handle: func(ctx context.Context, payload []byte) error {
				var sent struct{ TargetID string }
				if err := json.Unmarshal(payload, &sent); err != nil {
					return err
				}
				life := lb.get().life.Service
				if err := deliver(ctx, listenerNamed(t, life.Listeners(), lifecycle.LoginListenerID), targetevents.NameTargetLoginChanged, payload); err != nil {
					return err
				}
				if _, absent := life.Logins().Absent(sent.TargetID, "CLAUDE"); !absent {
					return fmt.Errorf("the lost sign-in of target %s is not held", sent.TargetID)
				}
				return nil
			},
		},
	)
}

// projectsListenersPact is what the desk-mention listener (onEntityCommented)
// and the standing agents' listener (standingListener, the Entity*Event structs)
// read of qits-projects' events, from the recordings of the implementing ticket
// an agent holds and another needs: its comment that mentions @desk, its
// unassignment (claimed false, no assignee) and its assignment, its block and
// its transition. Their projectId is the project's slug; they carry no
// projectSlug, so none is bound.
func projectsListenersPact(t *testing.T, lb *listenerBackend) contracts.ConsumerPact {
	const state = "an implementing ticket an agent holds and another needs"
	gm := contracts.MustReadGoldenMasters(t, projectsgoldenmasters.FS, "qits-projects-goservice")
	standing := func(name string) func(context.Context, []byte) error {
		return func(ctx context.Context, payload []byte) error {
			return deliver(ctx, listenerNamed(t, lb.get().agents.Listeners(), agents.StandingAgentsID), name, payload)
		}
	}
	assigned := []string{"entityId", "projectId", "number", "qualifiedId", "archetype", "title", "status",
		"previousAssignee", "previousAssigneeType", "previousAssigneeId", "changedBy", "changedByName", "assignedAt",
		"neededBy", "neededByQualifiedIds", "claimed"}
	return gm.EventPact(t, "qits-workspaces-goservice",
		contracts.GoldenEvent{
			Event: agents.NameEntityCommented, State: state, OperationID: "addWorkComment", Listener: agents.DeskMentionsID,
			Consumes: []string{"entityId", "qualifiedId", "mentions", "commentedAt"},
			Handle: func(ctx context.Context, payload []byte) error {
				return deliver(ctx, listenerNamed(t, lb.get().agents.Listeners(), agents.DeskMentionsID), agents.NameEntityCommented, payload)
			},
		},
		contracts.GoldenEvent{
			Event: agents.NameEntityCommented, State: state, OperationID: "addWorkComment", Listener: agents.StandingAgentsID,
			Consumes: []string{"entityId", "rootEntityId", "projectId", "number", "qualifiedId", "author", "authorName",
				"authorAgentOf", "changedBy", "mentions", "neededBy", "neededByQualifiedIds", "rootQualifiedId"},
			Handle: standing(agents.NameEntityCommented),
		},
		// The unassignment: the handler reads claimed, since the stream leaves the null assignee out (qits-5073).
		contracts.GoldenEvent{
			Event: agents.NameEntityAssigned, State: state, OperationID: "patchWork", Listener: agents.StandingAgentsID,
			Consumes: assigned, Exact: []string{"claimed"},
			Handle: standing(agents.NameEntityAssigned),
		},
		contracts.GoldenEvent{
			Event: agents.NameEntityAssigned, State: state, OperationID: "putWork", Listener: agents.StandingAgentsID,
			Consumes: append([]string{"assignee", "assigneeType", "assigneeId"}, assigned...),
			Handle:   standing(agents.NameEntityAssigned),
		},
		contracts.GoldenEvent{
			Event: agents.NameEntityTransitioned, State: state, OperationID: "setWorkStatus", Listener: agents.StandingAgentsID,
			Consumes: []string{"transitionedAt", "entities[].entityId", "entities[].number", "entities[].qualifiedId",
				"entities[].status", "entities[].statusBefore", "entities[].changedBy", "entities[].changedByName",
				"entities[].neededBy", "entities[].neededByQualifiedIds"},
			Handle: standing(agents.NameEntityTransitioned),
		},
		contracts.GoldenEvent{
			Event: agents.NameEntityBlockChanged, State: state, OperationID: "setWorkBlocked", Listener: agents.StandingAgentsID,
			Consumes: []string{"entityId", "projectId", "number", "qualifiedId", "blocked", "reason", "createdBy", "changedBy",
				"changedByName", "neededBy", "neededByQualifiedIds"},
			Handle: standing(agents.NameEntityBlockChanged),
		},
	)
}

// releaseListenersPact is what the thread notices (agents.ThreadCommented) and
// the branch-delivery notices (agents.BranchDeliveryChanged) read of
// qits-release's events. The comment is the one on a line its branch changed,
// with recipients, mentions and an anchor branch: no agent is active, so the
// listener announces it unattended. The deliveries are the three steps the
// listener selects (noticedStep): a fold that misses a branch (FAILED), a
// conflict and a move; step and failure are bound exactly, since the notice is
// chosen by them.
func releaseListenersPact(t *testing.T, lb *listenerBackend) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, releasegoldenmasters.FS, "qits-release-service")
	delivery := func(ctx context.Context, payload []byte) error {
		return deliver(ctx, listenerNamed(t, lb.get().agents.Listeners(), agents.DeliveryNoticesID), agents.NameBranchDeliveryChanged, payload)
	}
	delivered := []string{"projectSlug", "repository", "branch", "qualifiedId", "step"}
	return gm.EventPact(t, "qits-workspaces-goservice",
		contracts.GoldenEvent{
			Event: agents.NameThreadCommented, State: "a release request with a review thread on a line its branch changed",
			OperationID: "addReleaseRequestThreadComment", Listener: agents.ThreadNoticesID,
			Consumes: []string{"projectSlug", "releaseRequestQualifiedId", "threadId", "commentId",
				"revision", "first", "edited", "author", "startedBy", "anchor.path", "anchor.lineStart", "anchor.lineEnd",
				"recipients[].principal", "recipients[].rules", "anchorBranches[].branch", "anchorBranches[].addedBy",
				"anchorBranches[].workQualifiedId", "mentions"},
			Handle: func(ctx context.Context, payload []byte) error {
				var sent struct{ CommentID string }
				if err := json.Unmarshal(payload, &sent); err != nil {
					return err
				}
				b := lb.get()
				if err := deliver(ctx, listenerNamed(t, b.agents.Listeners(), agents.ThreadNoticesID), agents.NameThreadCommented, payload); err != nil {
					return err
				}
				for _, e := range b.life.Bus.Snapshot() {
					if u, ok := e.Payload.(agents.ThreadUnattended); ok && e.Name == agents.NameThreadUnattended && u.CommentID == sent.CommentID {
						return nil
					}
				}
				return fmt.Errorf("the comment %s that reached no agent was not announced unattended", sent.CommentID)
			},
		},
		contracts.GoldenEvent{
			Event: agents.NameBranchDeliveryChanged, Scenario: "fold-misses-a-branch", Listener: agents.DeliveryNoticesID,
			Consumes: append([]string{"failure", "foldAttempt", "foldSha"}, delivered...), Exact: []string{"step", "failure"},
			Handle: delivery,
		},
		contracts.GoldenEvent{
			Event: agents.NameBranchDeliveryChanged, Scenario: "fold-conflicts", Listener: agents.DeliveryNoticesID,
			Consumes: append([]string{"foldAttempt", "foldSha"}, delivered...), Exact: []string{"step"},
			Handle: delivery,
		},
		contracts.GoldenEvent{
			Event: agents.NameBranchDeliveryChanged, State: "a folded release request with two branches",
			OperationID: "moveReleaseRequestSource", Listener: agents.DeliveryNoticesID,
			Consumes: append([]string{"previousQualifiedId"}, delivered...), Exact: []string{"step"},
			Handle: delivery,
		},
	)
}

// githostListenersPact is what the repository names' listener
// (readableids.Renames.On) reads of qits-githost's RepositoryRenamed: it asks
// the git host for the renamed repository by its id.
func githostListenersPact(t *testing.T, lb *listenerBackend) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, githostgoldenmasters.FS, "qits-githost-goservice")
	return gm.EventPact(t, "qits-workspaces-goservice", contracts.GoldenEvent{
		Event: readableids.EventRepositoryRenamed, State: "a project with a wrapper repository", OperationID: "renameProjectRepository",
		Listener: readableids.ListenerID,
		Consumes: []string{"projectId", "repositoryId", "oldName", "newName", "renamedAt"},
		Handle: func(ctx context.Context, payload []byte) error {
			var sent struct{ RepositoryID string }
			if err := json.Unmarshal(payload, &sent); err != nil {
				return err
			}
			asked := &askedRepositories{}
			r := &readableids.Renames{DB: lb.get().pool, Repositories: asked}
			if err := deliver(ctx, r.Listener(), readableids.EventRepositoryRenamed, payload); err != nil {
				return err
			}
			if len(asked.keys) != 1 || asked.keys[0] != sent.RepositoryID {
				return fmt.Errorf("the rename of %s asked the git host for %v", sent.RepositoryID, asked.keys)
			}
			return nil
		},
	})
}

// idpListenersPact is what the listener for deleted leaders reads of
// qits-idp's UserDeleted: the id of the person, whose ad-hoc workspace has a
// live agent that is removed.
func idpListenersPact(t *testing.T, lb *listenerBackend) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, idpgoldenmasters.FS, "qits-idp-service")
	return gm.EventPact(t, "qits-workspaces-goservice", contracts.GoldenEvent{
		Event: agents.NameUserDeleted, State: "an admin signed in to the CLI", OperationID: "deleteUser",
		Listener: agents.DeletedLeadersID,
		Consumes: []string{"userId"},
		Handle: func(ctx context.Context, payload []byte) error {
			var sent struct{ UserID string }
			if err := json.Unmarshal(payload, &sent); err != nil {
				return err
			}
			b := lb.get()
			q := store.New(b.pool)
			w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: sent.UserID})
			if err != nil {
				return err
			}
			project, name := "contract", "deleted-leader"
			if _, err := q.InsertAdhocAgent(ctx, store.InsertAdhocAgentParams{ID: uuid.New(), WorkspaceID: &w.ID, RepositoryID: "r1",
				ProjectSlug: &project, AgentName: &name, WrapperBranch: &name, Harness: "CLAUDE", CreatedAt: time.Now()}); err != nil {
				return err
			}
			if err := deliver(ctx, listenerNamed(t, b.agents.Listeners(), agents.DeletedLeadersID), agents.NameUserDeleted, payload); err != nil {
				return err
			}
			left, err := q.ListLiveAdhocAgentsByLeader(ctx, sent.UserID)
			if err == nil && len(left) != 0 {
				err = fmt.Errorf("the deleted person %s still leads %d agents", sent.UserID, len(left))
			}
			return err
		},
	})
}

// askedRepositories is a git host that knows no repository and records what it was asked for.
type askedRepositories struct{ keys []string }

func (a *askedRepositories) Find(_ context.Context, key string) (lifecycle.Repository, bool, error) {
	a.keys = append(a.keys, key)
	return lifecycle.Repository{}, false, nil
}
