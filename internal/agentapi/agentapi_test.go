package agentapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agentapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The Java fixtures' ids (ProviderStates).
const (
	projectID        = "00000000-0000-4000-8000-00000000000e"
	otherProjectID   = "00000000-0000-4000-8000-0000000000ef"
	wrapperRepo      = "00000000-0000-4000-8000-000000000013"
	dispatchRepo     = "00000000-0000-4000-8000-000000000014"
	waitingRepo      = "00000000-0000-4000-8000-000000000017"
	attentionRepo    = "00000000-0000-4000-8000-000000000018"
	startupRepo      = "00000000-0000-4000-8000-00000000001a"
	otherRepo        = "00000000-0000-4000-8000-0000000000e1"
	releasedRepo     = "00000000-0000-4000-8000-000000000015"
	targetID         = "00000000-0000-4000-8000-000000000020"
	leaseID          = "00000000-0000-4000-8000-000000000023"
	agentActive      = "00000000-0000-4000-8000-0000000000a1"
	agentObsolete    = "00000000-0000-4000-8000-0000000000a2"
	agentRemoved     = "00000000-0000-4000-8000-0000000000a3"
	agentEpic        = "00000000-0000-4000-8000-0000000000a4"
	agentQueued      = "00000000-0000-4000-8000-0000000000a5"
	openWaitID       = "00000000-0000-4000-8000-0000000000b1"
	releaseRequestID = "00000000-0000-4000-8000-0000000000c1"
	ciRunID          = "00000000-0000-4000-8000-0000000000c2"
	contractCaller   = "contract-caller"
)

type item struct {
	id, qualified string
	epic          bool
	title         string
}

var (
	bugTicket   = item{"00000000-0000-4000-8000-000000000001", "contract-00000001-9", false, "Invoice totals are off by one cent"}
	epic        = item{"00000000-0000-4000-8000-000000000005", "contract-00000001-1", true, "Export invoices for the accountants"}
	feature     = item{"00000000-0000-4000-8000-000000000006", "contract-00000001-5", false, "PDF export"}
	task        = item{"00000000-0000-4000-8000-000000000010", "contract-00000001-4", false, "Download button on the invoice list"}
	improvement = item{"00000000-0000-4000-8000-00000000000a", "contract-00000001-10", false, "Remember the last export format"}
	maintenance = item{"00000000-0000-4000-8000-00000000000b", "contract-00000001-11", false, "Release request for billing-service is stuck"}
)

type server struct {
	t      *testing.T
	url    string
	idp    *testkit.Idp
	bearer string
	svc    *agents.Service
	db     *db.Pool
	q      *store.Queries
	daemon *fakeDaemon
	repos  *lt.Repos
	items  *fakeProjects
}

func start(t *testing.T) *server {
	t.Helper()
	pool := testkit.Database(t)
	s := &server{t: t, db: pool, q: store.New(pool), daemon: &fakeDaemon{live: map[int64]bool{}}, items: &fakeProjects{byID: map[string]agents.WorkItem{}},
		repos: &lt.Repos{Byid: map[string]lifecycle.Repository{}}}
	for _, r := range []string{wrapperRepo, dispatchRepo, waitingRepo, attentionRepo, startupRepo, releasedRepo} {
		s.repos.Byid[r] = lifecycle.Repository{ID: r, Name: "contract-qits", ProjectID: projectID, MainBranch: "main"}
	}
	s.repos.Byid[otherRepo] = lifecycle.Repository{ID: otherRepo, Name: "ledger", ProjectID: otherProjectID, MainBranch: "main"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s.svc = agents.New(&agents.Service{Settings: config.AgentDefaults(), Domain: "example.test", DB: pool, Lifecycle: &fakeLife{q: s.q},
		Repositories: s.repos, Projects: s.items, Daemon: s.daemon, Tokens: fakeTokens{}, Bus: &testkit.Bus{}, Log: log})
	s.idp = testkit.NewIdp(t)
	mux := http.NewServeMux()
	api.Register(mux, s.idp.Validator(), agentapi.Handlers(s.svc, nil), api.Tables...)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	s.bearer = s.idp.MintWith(t, map[string]any{"preferred_username": "alice", "sub": contractCaller}, api.Admin)
	return s
}

func (s *server) do(method, path, bearer string, body []byte) (int, []byte) {
	s.t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, s.url+path, r)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, out
}

func (s *server) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.db.Exec(context.Background(), sql, args...); err != nil {
		s.t.Fatalf("%s: %v", sql, err)
	}
}

// slot is a slot of repository with runtime status runtime; leased puts it
// under the fixture's lease on its target.
func (s *server) slot(repository, label, runtime string, leased bool) int64 {
	s.t.Helper()
	w, err := s.q.InsertSlot(context.Background(), store.InsertSlotParams{RepositoryID: repository})
	if err != nil {
		s.t.Fatal(err)
	}
	s.exec("update workspace set workspace_id = $1, runtime_status = $2 where id = $3", label, runtime, w.ID)
	if leased {
		s.exec(`update workspace set lease_id = $1, target_id = $2, commissioned_token_id = '00000000-0000-4000-8000-000000000022',
			commissioned_token_subject = 'contract-workspace-token', commissioned_token = 'qits_tok_contract-workspace' where id = $3`,
			leaseID, targetID, w.ID)
	}
	if runtime == store.RuntimeQueued && !leased && repository == waitingRepo {
		s.exec("update workspace set lease_id = $1 where id = $2", uuid.New(), w.ID)
	}
	return w.ID
}

// agent is Java ProviderStates.agent: an agent of the item in the slot.
func (s *server) agent(id string, slot *int64, state, run string, it item, repository string, created time.Time) {
	s.t.Helper()
	prefix := "ticket/"
	if it.epic {
		prefix = "epic/"
	}
	branch := prefix + it.qualified
	var ticket, epicID *string
	if it.epic {
		epicID = &it.id
	} else {
		ticket = &it.id
	}
	status := "VERIFIED"
	if state == store.AgentActive {
		status = "IMPLEMENTING"
	}
	refs := `["refs/heads/` + branch + `","refs/heads/` + branch + `-*"]`
	a, err := s.q.InsertAgent(context.Background(), store.InsertAgentParams{ID: uuid.MustParse(id), RepositoryID: repository,
		WorkID: it.id, EntityID: &it.qualified, TicketID: ticket, EpicID: epicID, WrapperBranch: branch, Harness: store.HarnessClaude,
		EntityTitle: &it.title, EntityStatus: &status, EntityBlocked: ptr(false), GitRefs: &refs, CreatedAt: created})
	if err != nil {
		s.t.Fatal(err)
	}
	now := time.Now()
	a.WorkspaceID, a.State, a.RunState, a.CommissionedTokenSubject, a.LastActivityAt = slot, state, run, ptr(contractCaller), &now
	if state != store.AgentActive {
		a.ObsoleteAt = &now
	}
	if state == store.AgentRemoved {
		a.RemovedAt = &now
	}
	if run == store.RunQueued {
		a.QueuedAt = &created
	}
	s.update(a)
}

func (s *server) update(a store.AgentWorktree) {
	s.t.Helper()
	if _, err := s.q.UpdateAgent(context.Background(), agents.Params(a)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *server) change(id string, fn func(a *store.AgentWorktree)) {
	s.t.Helper()
	a, err := s.q.GetAgent(context.Background(), uuid.MustParse(id))
	if err != nil {
		s.t.Fatal(err)
	}
	fn(&a)
	s.update(a)
}

func (s *server) byState(id string, slot *int64, state, run string) {
	ordinal := map[string]int{store.AgentActive: 0, store.AgentObsolete: 1, store.AgentRemoved: 2}[state]
	s.agent(id, slot, state, run, bugTicket, wrapperRepo, time.Now().Add(-time.Duration(ordinal)*time.Minute))
}

// wait is an OPEN wait of agent; subject fields when kind is set.
type wait struct {
	id, agent, label, event, path, ref string
	kind, targets                      string
	state                              *string
	stateAt                            *time.Time
	created                            time.Time
	expires, expectedBy                *time.Time
	subjectID, qualified               *string
}

func (s *server) wait(w wait) {
	s.t.Helper()
	sel := fmt.Sprintf(`{"event":%q,"when":[[{"path":%q,"op":"exact","value":%q}]]}`, w.event, w.path, w.ref)
	var kind, ref, targets *string
	var resolved *time.Time
	if w.kind != "" {
		kind, ref, targets, resolved = &w.kind, &w.ref, &w.targets, &w.created
	}
	s.exec(`insert into agent_wait (id, agent_id, label, selection, event_name, created_at, expires_at, subject_kind, subject_ref,
		target_states, subject_state, subject_state_at, subject_resolved_at, subject_expected_by, subject_id, subject_qualified_id)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		w.id, w.agent, w.label, sel, w.event, w.created, w.expires, kind, ref, targets, w.state, w.stateAt, resolved, w.expectedBy,
		w.subjectID, w.qualified)
}

// openWait: the bug ticket's agent waits on a release request, two hours to run.
func (s *server) openWait() {
	now := time.Now()
	s.wait(wait{id: openWaitID, agent: agentActive, label: "release-request " + releaseRequestID, event: "ReleaseRequestStateChanged",
		path: "releaseRequestId", ref: releaseRequestID, created: now, expires: ptr(now.Add(2 * time.Hour))})
	// Java's selection has a second condition (state FINALIZED).
	s.exec(`update agent_wait set selection = $1 where id = $2`,
		`{"event":"ReleaseRequestStateChanged","when":[[{"path":"releaseRequestId","op":"exact","value":"`+releaseRequestID+
			`"},{"path":"state","op":"exact","value":"FINALIZED"}]]}`, openWaitID)
}

func ptr[T any](v T) *T { return &v }

// The provider states of the golden masters this package answers (Java
// ProviderStates, the agent ones).
var states = map[string]func(s *server){
	"a-wrapper-repository-and-a-ticket-to-dispatch": func(s *server) {
		s.slot(waitingRepo, "contract-waiting", store.RuntimeQueued, false)
	},
	"a-project-with-agents-bound-to-work-items": func(s *server) {
		slot := s.slot(wrapperRepo, "ws-contract", store.RuntimeRunning, true)
		s.byState(agentRemoved, &slot, store.AgentRemoved, store.RunYielded)
		s.byState(agentObsolete, &slot, store.AgentObsolete, store.RunYielded)
		s.byState(agentActive, &slot, store.AgentActive, store.RunRunning)
		sha := "0123456789abcdef0123456789abcdef01234567"
		if err := s.q.UpsertAgentBranch(context.Background(), store.UpsertAgentBranchParams{AgentID: uuid.MustParse(agentActive),
			RepositoryID: releasedRepo, Branch: "ticket/contract-00000001-9-totals", Sha: &sha, PushedAt: time.Now()}); err != nil {
			s.t.Fatal(err)
		}
	},
	"an-agent-working-on-a-ticket": func(s *server) {
		slot := s.slot(wrapperRepo, "ws-contract", store.RuntimeQueued, false)
		s.byState(agentActive, &slot, store.AgentActive, store.RunRunning)
	},
	"a-work-item-with-no-workspaces":                func(*server) {},
	"no-agent-with-that-id":                         func(*server) {},
	"a-project-with-workspace-slots-hosting-agents": func(s *server) { slotsHostingAgents(s) },
	"a-workspace-slot-hosting-agents":               func(s *server) { slotsHostingAgents(s) },
	"an-agent-whose-workspace-is-starting": func(s *server) {
		slot := s.slot(wrapperRepo, "ws-contract", store.RuntimeProvisioning, true)
		s.byState(agentActive, &slot, store.AgentActive, store.RunRunning)
		s.openWait()
	},
	"an-agent-with-a-saved-prompt-draft":               func(s *server) { agentInARunningSlot(s) },
	"an-agent-whose-workspace-daemon-is-not-connected": func(s *server) { agentInARunningSlot(s) },
	"an-agent-with-leftover-work": func(s *server) {
		slot := agentInARunningSlot(s)
		s.daemon.serve(slot)
	},
	"an-agent-in-the-middle-of-a-turn": func(s *server) {
		slot := s.slot(wrapperRepo, "ws-contract", store.RuntimeRunning, true)
		s.byState(agentActive, &slot, store.AgentActive, store.RunRunning)
		s.change(agentActive, func(a *store.AgentWorktree) { a.CommandID = ptr("contract-command-1") })
		s.daemon.serve(slot)
	},
	"an-agent-waiting-for-a-workspace-slot": func(s *server) {
		s.agent(agentQueued, nil, store.AgentActive, store.RunQueued, improvement, wrapperRepo, time.Now())
	},
	"a-stopped-workspace-slot": func(s *server) {
		slot := s.slot(wrapperRepo, "ws-contract", store.RuntimeStopped, false)
		s.byState(agentActive, &slot, store.AgentActive, store.RunYielded)
	},
	"a-project-with-agents-needing-attention":              agentsNeedingAttention,
	"a-project-with-an-agent-overdue-on-a-release-request": agentOverdueOnARequest,
	"a-project-with-agents-starting-up":                    agentsStartingUp,
}

func slotsHostingAgents(s *server) {
	slot := s.slot(wrapperRepo, "ws-contract", store.RuntimeRunning, true)
	// Each created as it is written, so newest first is the reverse order.
	s.agent(agentEpic, &slot, store.AgentActive, store.RunYielded, epic, wrapperRepo, time.Now())
	s.byState(agentActive, &slot, store.AgentActive, store.RunRunning)
	s.openWait()
	s.agent(agentQueued, nil, store.AgentActive, store.RunQueued, improvement, wrapperRepo, time.Now())
}

func agentInARunningSlot(s *server) int64 {
	slot := s.slot(wrapperRepo, "ws-contract", store.RuntimeRunning, true)
	s.byState(agentActive, &slot, store.AgentActive, store.RunRunning)
	s.change(agentActive, func(a *store.AgentWorktree) { a.StartedWorkspaceID = &slot })
	return slot
}

var subjectStateAt = time.Date(2026, 10, 20, 10, 42, 0, 0, time.UTC)

const rrTargets = `["FINALIZED","REJECTED","FAILED","WITHDRAWN","OBSOLETE"]`

func agentsNeedingAttention(s *server) {
	now := time.Now()
	slot := s.slot(attentionRepo, "ws-contract", store.RuntimeQueued, false)
	at := func(id string, it item, age int) {
		s.agent(id, &slot, store.AgentActive, store.RunRunning, it, attentionRepo, now.Add(-time.Duration(age)*time.Minute))
	}
	at("00000000-0000-4000-8000-0000000000a6", bugTicket, 1)
	s.wait(wait{id: "00000000-0000-4000-8000-0000000000b2", agent: "00000000-0000-4000-8000-0000000000a6",
		label: "release request contract-qits-rr-368 to end", event: "ReleaseRequestStateChanged", path: "releaseRequestId",
		ref: releaseRequestID, kind: "RELEASE_REQUEST", targets: rrTargets, state: ptr("FINALIZED"), stateAt: &subjectStateAt,
		created: now.Add(-2 * time.Hour), subjectID: ptr(releaseRequestID), qualified: ptr("contract-qits-rr-368")})

	at("00000000-0000-4000-8000-0000000000a7", epic, 2)
	s.change("00000000-0000-4000-8000-0000000000a7", func(a *store.AgentWorktree) {
		blockedAt := now.Add(-(50*time.Minute + 5*time.Second))
		a.EntityBlocked, a.BlockSource, a.BlockAuthor = ptr(true), ptr("EXPLICIT"), ptr("contract-person")
		a.BlockedAt, a.DeskAskedAt = &blockedAt, ptr(blockedAt.Add(-2*time.Hour))
	})

	at("00000000-0000-4000-8000-0000000000a8", feature, 3)
	s.change("00000000-0000-4000-8000-0000000000a8", func(a *store.AgentWorktree) {
		a.WaitingSince = ptr(now.Add(-(42*time.Minute + 5*time.Second)))
		a.NudgeCount, a.NudgedAt = 3, ptr(now.Add(-time.Hour))
	})

	at("00000000-0000-4000-8000-0000000000a9", task, 4)
	s.wait(wait{id: "00000000-0000-4000-8000-0000000000b3", agent: "00000000-0000-4000-8000-0000000000a9",
		label: "CI run 00000000 to end", event: "BuildStatusChanged", path: "runId", ref: ciRunID, kind: "CI_RUN",
		targets: `["SUCCESS","FAILED","CANCELLED","CONFIG_ERROR","TIMED_OUT"]`, state: ptr("RUNNING"),
		stateAt: ptr(now.Add(-(100*time.Minute + 5*time.Second))), created: now.Add(-110 * time.Minute),
		subjectID: ptr(ciRunID), expectedBy: ptr(now.Add(-(65*time.Minute + 5*time.Second)))})

	at("00000000-0000-4000-8000-0000000000aa", improvement, 5)
	s.wait(wait{id: "00000000-0000-4000-8000-0000000000b4", agent: "00000000-0000-4000-8000-0000000000aa",
		label: "work " + task.qualified + " VERIFIED", event: "EntityTransitioned", path: "entities[].entityId", ref: task.id,
		kind: "WORK_ITEM", targets: `["VERIFIED"]`, state: ptr("IMPLEMENTING"), stateAt: &subjectStateAt,
		created: now.Add(-30 * time.Minute), subjectID: ptr(task.id), qualified: ptr(task.qualified)})
	s.wait(wait{id: "00000000-0000-4000-8000-0000000000b5", agent: "00000000-0000-4000-8000-0000000000aa",
		label: "a comment on " + task.qualified, event: "EntityCommented", path: "entityId", ref: task.id, kind: "COMMENTS",
		targets: `[]`, created: now.Add(-1700 * time.Second)})
	s.svc.ReevaluateAll(context.Background())
}

func agentOverdueOnARequest(s *server) {
	now := time.Now()
	slot := s.slot(attentionRepo, "ws-contract", store.RuntimeQueued, false)
	id := "00000000-0000-4000-8000-0000000000b7"
	overdueRR := "00000000-0000-4000-8000-0000000000ba"
	s.agent(id, &slot, store.AgentActive, store.RunRunning, maintenance, attentionRepo, now.Add(-time.Minute))
	s.wait(wait{id: "00000000-0000-4000-8000-0000000000b8", agent: id, label: "release request contract-qits-rr-369 to end",
		event: "ReleaseRequestStateChanged", path: "releaseRequestId", ref: overdueRR, kind: "RELEASE_REQUEST", targets: rrTargets,
		state: ptr("RELEASED"), stateAt: ptr(now.Add(-(3*time.Hour + 5*time.Minute + 5*time.Second))), created: now.Add(-4 * time.Hour),
		subjectID: ptr(overdueRR), qualified: ptr("contract-qits-rr-369")})
	s.wait(wait{id: "00000000-0000-4000-8000-0000000000b9", agent: id, label: "a comment on " + maintenance.qualified,
		event: "EntityCommented", path: "entityId", ref: maintenance.id, kind: "COMMENTS", targets: `[]`, created: now.Add(-3 * time.Hour),
		subjectID: ptr(maintenance.id), qualified: ptr(maintenance.qualified)})
	s.svc.ReevaluateAll(context.Background())
}

func agentsStartingUp(s *server) {
	now := time.Now()
	s.slot(waitingRepo, "contract-waiting", store.RuntimeQueued, false)
	provisioning := s.slot(startupRepo, "ws-contract-1", store.RuntimeProvisioning, false)
	s.exec("update workspace set runtime_error = 'pulling the workspace image' where id = $1", provisioning)
	running := s.slot(startupRepo, "ws-contract-2", store.RuntimeRunning, false)
	up := func(id string, slot *int64, run string, it item, age int) {
		s.agent(id, slot, store.AgentActive, run, it, startupRepo, now.Add(-time.Duration(age)*time.Minute))
	}
	up("00000000-0000-4000-8000-0000000000ab", nil, store.RunQueued, improvement, 1)
	s.change("00000000-0000-4000-8000-0000000000ab", func(a *store.AgentWorktree) { a.QueuedAt = ptr(now.Add(-time.Minute)) })
	up("00000000-0000-4000-8000-0000000000ac", &provisioning, store.RunRunning, epic, 2)
	s.change("00000000-0000-4000-8000-0000000000ac", func(a *store.AgentWorktree) { a.PlacedAt = ptr(now.Add(-110 * time.Second)) })
	up("00000000-0000-4000-8000-0000000000ad", &running, store.RunRunning, bugTicket, 3)
	s.change("00000000-0000-4000-8000-0000000000ad", func(a *store.AgentWorktree) { a.PlacedAt = ptr(now.Add(-170 * time.Second)) })
	for i, id := range []string{"00000000-0000-4000-8000-0000000000ae", "00000000-0000-4000-8000-0000000000af"} {
		age := 4 + i
		it := feature
		if i == 1 {
			it = task
		}
		up(id, &running, store.RunRunning, it, age)
		s.change(id, func(a *store.AgentWorktree) {
			placed := now.Add(-(time.Duration(age)*time.Minute - 10*time.Second))
			a.PlacedAt, a.StartedAt, a.StartedWorkspaceID = &placed, ptr(placed.Add(5*time.Second)), &running
		})
	}
	// The daemon is connected; its two reports are frames through it.
	s.daemon.mu.Lock()
	s.daemon.live[running] = true
	s.daemon.mu.Unlock()
	frames := s.svc.Listener()
	for id, st := range map[string][2]string{"00000000-0000-4000-8000-0000000000ae": {"IDLE", "Stop"},
		"00000000-0000-4000-8000-0000000000af": {"BUSY", "UserPromptSubmit"}} {
		frames.DaemonFrame(running, daemonproto.AgentActivity{CommandID: ptr("contract-command-" + id[len(id)-2:]),
			State: ptr(st[0]), HookEvent: ptr(st[1]), At: time.Now().UnixMilli(), AgentID: ptr(id), BackgroundWork: ptr(false)})
	}
}

type golden struct {
	States []struct {
		Slug       string            `json:"slug"`
		Params     map[string]string `json:"params"`
		Operations []struct {
			OperationID string            `json:"operationId"`
			Method      string            `json:"method"`
			Path        string            `json:"path"`
			Query       map[string]string `json:"query"`
			Body        json.RawMessage   `json:"body"`
			Status      int               `json:"status"`
			File        string            `json:"file"`
			Frozen      struct {
				IDs, Numbers, Strings []string
				ListFilteredTo        *string `json:"listFilteredTo"`
			} `json:"frozen"`
		} `json:"operations"`
	} `json:"states"`
}

var param = regexp.MustCompile(`\{([A-Za-z]+)\}`)

// TestGoldenMasters answers every recorded agent request of the Java
// service's golden masters (testdata/golden-masters, copied from
// qits-workspaces-service) with the same status and body: ids the Java
// recorder froze and instants compare as present or null.
func TestGoldenMasters(t *testing.T) {
	dir := filepath.Join("testdata", "golden-masters")
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index golden
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, state := range index.States {
		setup, ok := states[state.Slug]
		if !ok {
			t.Errorf("no setup for the state %s", state.Slug)
			continue
		}
		for _, op := range state.Operations {
			n++
			t.Run(state.Slug+"/"+op.OperationID, func(t *testing.T) {
				s := start(t)
				setup(s)
				expand := func(v string) string {
					return param.ReplaceAllStringFunc(v, func(m string) string { return state.Params[m[1:len(m)-1]] })
				}
				path := expand(op.Path)
				if len(op.Query) > 0 {
					var q []string
					for k, v := range op.Query {
						q = append(q, k+"="+expand(v))
					}
					path += "?" + strings.Join(q, "&")
				}
				var body []byte
				if len(op.Body) > 0 && string(op.Body) != "null" {
					body = []byte(expand(string(op.Body)))
				}
				code, got := s.do(op.Method, path, s.bearer, body)
				if code != op.Status {
					t.Fatalf("%d, want %d: %s", code, op.Status, got)
				}
				want, err := os.ReadFile(filepath.Join(dir, op.File))
				if err != nil {
					t.Fatal(err)
				}
				if op.Frozen.ListFilteredTo != nil {
					got = filtered(t, got, *op.Frozen.ListFilteredTo, state.Params)
				}
				frozen := slices.Concat(op.Frozen.IDs, op.Frozen.Numbers, op.Frozen.Strings)
				g, w := normalise(t, got, frozen), normalise(t, want, frozen)
				if g != w {
					t.Fatalf("body\n%s\nwant\n%s", g, w)
				}
			})
		}
	}
	if n != 30 {
		t.Fatalf("%d recorded requests, want 30", n)
	}
}

// filtered keeps the entries of the list at path whose JSON holds one of
// the state's parameter values, as the Java recorder filtered them.
func filtered(t *testing.T, raw []byte, path string, params map[string]string) []byte {
	t.Helper()
	key := strings.TrimPrefix(path, "$.")
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	var list []json.RawMessage
	_ = json.Unmarshal(body[key], &list)
	kept := []json.RawMessage{}
	for _, e := range list {
		for _, v := range params {
			if strings.Contains(string(e), v) {
				kept = append(kept, e)
				break
			}
		}
	}
	b, _ := json.Marshal(kept)
	body[key] = b
	// The key order of the answer is kept: only the one member changes.
	out := bytes.Replace(raw, raw[bytes.Index(raw, []byte(`"`+key+`":`)):], append([]byte(`"`+key+`":`), append(b, '}')...), 1)
	return out
}

var instant = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})$`)

func normalise(t *testing.T, raw []byte, frozen []string) string {
	t.Helper()
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("no JSON: %s", raw)
	}
	for _, p := range frozen {
		v = freeze(v, splitPath(strings.TrimPrefix(p, "$.")))
	}
	v = instants(v)
	out, _ := json.MarshalIndent(v, "", "  ")
	return keyOrder(raw) + "\n" + string(out)
}

// splitPath splits a.b[*].c into a, b[*], c; [*][*] stays with its key.
func splitPath(p string) []string { return strings.Split(p, ".") }

func freeze(v any, path []string) any {
	if len(path) == 0 {
		if v == nil {
			return nil
		}
		return "<frozen>"
	}
	key := path[0]
	stars := strings.Count(key, "[*]")
	key = strings.ReplaceAll(key, "[*]", "")
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	child, ok := m[key]
	if !ok {
		return v
	}
	m[key] = freezeAll(child, stars, path[1:])
	return v
}

func freezeAll(v any, stars int, rest []string) any {
	if stars == 0 {
		return freeze(v, rest)
	}
	list, ok := v.([]any)
	if !ok {
		return v
	}
	for i := range list {
		list[i] = freezeAll(list[i], stars-1, rest)
	}
	return list
}

func instants(v any) any {
	switch t := v.(type) {
	case string:
		if instant.MatchString(t) {
			return "<instant>"
		}
	case []any:
		for i := range t {
			t[i] = instants(t[i])
		}
	case map[string]any:
		for k := range t {
			t[k] = instants(t[k])
		}
	}
	return v
}

func keyOrder(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var keys []string
	var walk func() bool
	walk = func() bool {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		d, ok := tok.(json.Delim)
		if !ok {
			return true
		}
		for dec.More() {
			if d == '{' {
				k, err := dec.Token()
				if err != nil {
					return false
				}
				keys = append(keys, k.(string))
			}
			if !walk() {
				return false
			}
		}
		_, err = dec.Token()
		return err == nil
	}
	walk()
	return strings.Join(keys, ",")
}

// --- fakes ---------------------------------------------------------------------------------------

type fakeLife struct{ q *store.Queries }

func (f *fakeLife) CreateSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	return f.q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: repositoryID})
}

// Start asks for a lease, as the lifecycle does: the slot is QUEUED.
func (f *fakeLife) Start(ctx context.Context, id int64) (string, error) {
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return "", err
	}
	l := uuid.New()
	_, err = f.q.UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: w.ID, Status: w.Status, RuntimeStatus: store.RuntimeQueued,
		Preamble: w.Preamble, LeaseID: &l, OomKills: w.OomKills, QueuedAt: ptr(time.Now())})
	return "", err
}

func (f *fakeLife) Stop(context.Context, int64, string) error              { return nil }
func (f *fakeLife) Discard(context.Context, int64, string) error           { return nil }
func (f *fakeLife) AnnounceRemoved(context.Context, int64, string, string) {}
func (f *fakeLife) Logins() *lifecycle.Logins                              { return nil }

// fakeDaemon: a served slot's daemon is Java's stub: its cleanup check finds
// leftover work, it takes an interrupt, and knows no other agent verb.
type fakeDaemon struct {
	mu     sync.Mutex
	live   map[int64]bool
	served map[int64]bool
}

func (d *fakeDaemon) serve(row int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.live[row] = true
	if d.served == nil {
		d.served = map[int64]bool{}
	}
	d.served[row] = true
}

func (d *fakeDaemon) Live(row int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.live[row]
}

func (d *fakeDaemon) Do(_ context.Context, row int64, r daemonhost.Request) (*daemonhost.Answer, error) {
	d.mu.Lock()
	served := d.served[row]
	d.mu.Unlock()
	if !served {
		return nil, daemonhost.ErrNoTunnel
	}
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/interrupt"):
		return &daemonhost.Answer{Status: 200, Body: []byte(`{}`)}, nil
	case strings.HasSuffix(r.Path, "/cleanup-check"):
		return &daemonhost.Answer{Status: 200, Body: []byte(`{"clean":false,"dirty":["qits-ci-service"],"unpushed":[{"repository":"wrapper",` +
			`"branch":"ticket/contract-00000001-9","commits":1}],"busy":false}`)}, nil
	}
	return &daemonhost.Answer{Status: 404, Body: []byte(`{"message":"Unknown agent"}`)}, nil
}

type fakeTokens struct{}

func (fakeTokens) CommissionAgent(_ context.Context, agentID, _ string, _ []string) (lifecycle.Token, error) {
	return lifecycle.Token{ID: "tok-" + agentID, Value: "secret", Subject: "tok-agent-" + agentID}, nil
}
func (fakeTokens) Delete(context.Context, string) {}

type fakeProjects struct {
	mu   sync.Mutex
	byID map[string]agents.WorkItem
	down bool
}

func (f *fakeProjects) WorkItem(_ context.Context, ref string) (agents.WorkItem, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return agents.WorkItem{}, false, errors.New("qits-projects did not answer")
	}
	w, ok := f.byID[ref]
	return w, ok, nil
}
func (f *fakeProjects) ReportWaiting(context.Context, string, agents.Waiting) error { return nil }
func (f *fakeProjects) Block(context.Context, string, string) (string, error) {
	return agents.Blocked, nil
}
func (f *fakeProjects) Repositories(context.Context, string) ([]lifecycle.Repository, error) {
	return nil, nil
}
func (f *fakeProjects) ProjectSlugs(context.Context) (map[string]string, error) {
	return map[string]string{projectID: "contract-qits"}, nil
}

func mustUUID(s string) uuid.UUID { return uuid.MustParse(s) }
