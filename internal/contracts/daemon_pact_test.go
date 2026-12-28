package contracts_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	daemongoldenmasters "qits.wohlben.eu/qits-workspace-daemon-golden-masters"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/projectmemory"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
)

// The daemon states of the golden masters.
const (
	signedIn         = "a workspace daemon with a signed-in harness"
	nobodySignedIn   = "a workspace daemon with a harness nobody signed in"
	agentRunning     = "a workspace daemon with an agent running"
	adhocRunning     = "a workspace daemon with an ad-hoc agent running"
	agentBusy        = "a workspace daemon with an agent busy in the background"
	uncommittedWork  = "a workspace daemon with an agent whose worktree holds uncommitted work"
	worktreeFiles    = "a workspace daemon with an agent whose worktree holds files"
	sessionFilesGone = "a workspace daemon with an agent whose session files are gone"
	messageTaken     = "a workspace daemon with an agent that took a message"
	memoryFiles      = "a workspace daemon with memory files"
	noMemoryFiles    = "a workspace daemon without memory files"
	memoryFileLinked = "a workspace daemon with a memory file that cannot be copied"
	daemonClient     = "internal/daemonhost.Client.Do"
	// The end of a session for a new one (qits-5513).
	agentAtRest      = "a workspace daemon with an agent at rest"
	agentInATurn     = "a workspace daemon with an agent in a turn"
	backgroundShell  = "a workspace daemon with an agent whose background shell runs on"
	agentInADialog   = "a workspace daemon with an agent in a dialog"
	halfTypedPrompt  = "a workspace daemon with an agent with a half-typed prompt"
	agentStarting    = "a workspace daemon with an agent that is starting"
	inputLineTaken   = "a workspace daemon with an agent whose input line is taken"
	inAnotherSession = "a workspace daemon with an agent in another session"
	harnessStopped   = "a workspace daemon with an agent whose harness was stopped"
)

// The memory files of the recordings (qits-5408).
const (
	memoryIndex, memoryNote = "-workspace/MEMORY.md", "-workspace/short-answers.md"
	memoryIndexBefore       = "- [Short answers](short-answers.md)\n"
	memoryIndexAfter        = memoryIndexBefore + "- [No commits](no-commits.md)\n"
	// The hashes of memoryIndexBefore and of the note.
	memoryIndexSHA = "58340d3d9e2ac7fe8699c679133d099785d644100b13ce2f8ab0076fff57a2b0"
	memoryNoteSHA  = "56b4f2fa90997a380a5e6bf1d2dc37b2975f181f5342bdab05763a4f5e6985ee"
	// A hash neither has: memoryIndexAfter's.
	memoryOtherSHA = "38030d6fda4509486557e897ecf581dbeb2084422a9e8ced32eae050922232e8"
)

// The session the session-files rows name (the recordings' request body).
const lostSession = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"

// daemonPact is this service's calls into a workspace daemon, built from its golden masters
// (qits.<domain>/qits-workspace-daemon-golden-masters), the rows of the Java service's pact
// (pacts/qits-workspaces-service_qits-workspace-daemon.json). Each call goes the way the service
// sends it: through a daemon's tunnel (a fake daemon that hands its API to the mock).
func daemonPact(t *testing.T) contracts.ConsumerPact {
	daemon := contracts.MustReadGoldenMasters(t, daemongoldenmasters.FS, "qits-workspace-daemon")
	reconcile := contracts.OnSchedule("AgentService.reconcile")
	cleanupCheck := []string{"clean", "delivered", "dirty", "unpushed", "inRelease", "busy"}
	// The 404 of an agent the daemon does not know, read by its code (qits-4385): NO_SUCH_AGENT from a
	// cleanup check and a removal, AGENT_NOT_STARTED from a turn and an entity.
	unknown, byCode := []string{"code", "message"}, []string{"code"}
	// What the lifecycle adds to the recorded cleanup check (qits-5499); a daemon from before it ignores it.
	whole := map[string]string{"whole": "true"}
	start := func(sessionID *string) agents.StartRequest {
		return agents.StartRequest{AgentID: "00000000-0000-4000-8000-0000000000a1", WorkID: "00000000-0000-4000-8000-000000000001",
			EntityID: ptr("contract-00000001-10"), WrapperBranch: "ticket/contract-00000001-10", Harness: "CLAUDE",
			Env: map[string]string{}, SessionID: sessionID, Instruction: ptr("Work the ticket.")}
	}
	// call is a row whose call is made through the agent machinery's daemon client.
	call := func(trigger contracts.Trigger, state, op, variant string, consumes []string,
		do func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error) contracts.GoldenRow {
		var exact []string
		if slices.Contains(consumes, "code") {
			exact = byCode
		}
		return contracts.GoldenRow{Trigger: trigger, State: state, OperationID: op, Variant: variant, Client: daemonClient,
			Consumes: consumes, Exact: exact,
			Call: func(ctx context.Context, base string, rec contracts.Operation) error {
				host, row := daemonAt(t, base, rec.Params["workspaceRowId"])
				return do(ctx, agents.NewDaemonClient(agents.DaemonHost{Host: host}), row, uuid.MustParse(rec.Params["agentId"]))
			}}
	}
	want := func(got, want daemonhost.Outcome) error {
		if got != want {
			return fmt.Errorf("the call came to %s, want %s", got, want)
		}
		return nil
	}
	cleanup := func(state string, found, unknownAgent, clean, busy bool) contracts.GoldenRow {
		consumes := cleanupCheck
		if unknownAgent {
			consumes = unknown
		}
		return call(reconcile, state, "agentCleanupCheck", "", consumes,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				f, u, cl, b := c.CleanupCheck(ctx, row, agent, nil)
				if f != found || u != unknownAgent || (found && (cl != clean || b != busy)) {
					return fmt.Errorf("the cleanup check read found %v, unknown %v, clean %v, busy %v", f, u, cl, b)
				}
				return nil
			})
	}
	wholeCheck := func(state string, unknownAgent bool, consumes []string) contracts.GoldenRow {
		row := call(contracts.OnOperation("endWorker"), state, "agentCleanupCheck", "", consumes,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				if found, u, clean, _ := c.CleanupCheck(ctx, row, agent, ptr(true)); found == unknownAgent || u != unknownAgent || clean {
					return fmt.Errorf("the cleanup check read found %v, unknown %v, clean %v", found, u, clean)
				}
				return nil
			})
		row.Query = whole
		return row
	}
	remove := func(trigger contracts.Trigger, state, variant string, force bool, outcome daemonhost.Outcome, consumes []string) contracts.GoldenRow {
		return call(trigger, state, "removeAgentWorktree", variant, consumes,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				return want(c.Remove(ctx, row, agent, force), outcome)
			})
	}
	turn := func(state string, outcome daemonhost.Outcome, consumes []string) contracts.GoldenRow {
		return call(reconcile, state, "deliverAgentTurn", "", consumes,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				return want(c.Turn(ctx, row, agent, "Carry on."), outcome)
			})
	}
	entity := func(state string, outcome daemonhost.Outcome, consumes []string) contracts.GoldenRow {
		return call(reconcile, state, "setAgentEntity", "", consumes,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				return want(c.Entity(ctx, row, agent, ptr("Fix the login"), ptr("IMPLEMENTING"), false), outcome)
			})
	}
	sessionName := func(state string, outcome daemonhost.Outcome, consumes []string) contracts.GoldenRow {
		return call(reconcile, state, "setAgentSessionName", "", consumes,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				return want(c.SessionName(ctx, row, agent, "adhoc-indigo-ferret 2/5"), outcome)
			})
	}
	harness := func(state string, outcome daemonhost.Outcome, consumes []string) contracts.GoldenRow {
		return call(reconcile, state, "getAgentWorktree", "", consumes,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				running, command, session, o := c.Harness(ctx, row, agent)
				if found := outcome == daemonhost.OutcomeOK; running != found || (command != nil) != found || (session != nil) != found {
					return fmt.Errorf("the harness read running %v, command %v, session %v", running, command, session)
				}
				return want(o, outcome)
			})
	}
	yield := func(trigger contracts.Trigger) contracts.GoldenRow {
		return call(trigger, agentRunning, "yieldAgent", "", nil,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				return want(c.Yield(ctx, row, agent), daemonhost.OutcomeOK)
			})
	}
	yieldIdle := func(state, why string) contracts.GoldenRow {
		var consumes []string
		if why != "" {
			consumes = []string{"reason"}
		}
		row := call(reconcile, state, "yieldIdleAgent", "", consumes,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				if got, unknown := c.YieldIdle(ctx, row, agent, lostSession); got != why || unknown {
					return fmt.Errorf("the end of the session waits for %q, unknown %v, want %q", got, unknown, why)
				}
				return nil
			})
		row.Exact = consumes
		return row
	}
	clearGoal := func(state, want string, consumes []string) contracts.GoldenRow {
		row := call(reconcile, state, "clearAgentGoal", "", consumes,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				if got, ended := c.ClearGoal(ctx, row, agent, "VERIFIED or later: contract-00000001-10."); got != want || ended != (want != "") {
					return fmt.Errorf("the goal came to %q, ended %v, want %q", got, ended, want)
				}
				return nil
			})
		if want != "" {
			row.Exact = consumes
		}
		return row
	}
	// memory is a call of the memory files' sync (qits-5408), which runs before an agent's start and on the
	// daemon's nudge.
	memory := func(state, op string, consumes []string, do func(ctx context.Context, v projectmemory.Volume) error) contracts.GoldenRow {
		var exact []string
		if slices.Contains(consumes, "code") {
			exact = byCode
		}
		return contracts.GoldenRow{Trigger: reconcile, State: state, OperationID: op, Client: daemonClient, Consumes: consumes, Exact: exact,
			Call: func(ctx context.Context, base string, rec contracts.Operation) error {
				host, row := daemonAt(t, base, rec.Params["workspaceRowId"])
				return do(ctx, projectmemory.Volume{Daemon: host.Client, WorkspaceID: row})
			}}
	}
	memoryList := func(state string, files, skipped int, consumes ...string) contracts.GoldenRow {
		return memory(state, "listMemoryFiles", append([]string{"volumeId", "complete"}, consumes...),
			func(ctx context.Context, v projectmemory.Volume) error {
				l, err := v.List(ctx)
				if err == nil && (!l.Complete || len(l.Files) != files || len(l.Skipped) != skipped) {
					err = fmt.Errorf("the list read %+v", l)
				}
				return err
			})
	}
	memoryWrite := func(state, content, expected string, consumes []string, want error) contracts.GoldenRow {
		return memory(state, "writeMemoryFile", consumes, func(ctx context.Context, v projectmemory.Volume) error {
			err := v.Write(ctx, memoryIndex, []byte(content), time.Date(2026, 1, 2, 3, 4, 5, 678e6, time.UTC), expected)
			if !errors.Is(err, want) {
				return fmt.Errorf("the write came to %v, want %v", err, want)
			}
			return nil
		})
	}
	memoryDelete := func(state, expected string, consumes []string, want error) contracts.GoldenRow {
		return memory(state, "deleteMemoryFile", consumes, func(ctx context.Context, v projectmemory.Volume) error {
			if err := v.Delete(ctx, memoryNote, expected); !errors.Is(err, want) {
				return fmt.Errorf("the deletion came to %v, want %v", err, want)
			}
			return nil
		})
	}
	listed := []string{"files[*].path", "files[*].sha256", "files[*].size", "files[*].modifiedAt"}
	return daemon.Pact(t, "qits-workspaces-goservice", nil,
		// The memory files of the project (qits-5408).
		memoryList(memoryFiles, 2, 0, listed...),
		memoryList(noMemoryFiles, 0, 0, "files"),
		memoryList(memoryFileLinked, 2, 1, append(listed, "skipped[*]")...),
		memory(memoryFiles, "readMemoryFile", []string{"path", "sha256", "modifiedAt", "content"},
			func(ctx context.Context, v projectmemory.Volume) error {
				f, content, err := v.Read(ctx, memoryIndex)
				if err == nil && (f.SHA256 != memoryIndexSHA || string(content) != memoryIndexBefore) {
					err = fmt.Errorf("the file read %+v, %q", f, content)
				}
				return err
			}),
		memory(noMemoryFiles, "readMemoryFile", unknown, func(ctx context.Context, v projectmemory.Volume) error {
			if _, _, err := v.Read(ctx, memoryIndex); !errors.Is(err, projectmemory.ErrNoFile) {
				return fmt.Errorf("the read of an absent file came to %v", err)
			}
			return nil
		}),
		memoryWrite(memoryFiles, memoryIndexAfter, memoryIndexSHA, []string{"sha256"}, nil),
		memoryWrite(noMemoryFiles, memoryIndexBefore, "", []string{"sha256"}, nil),
		memoryWrite(memoryFileLinked, memoryIndexAfter, memoryOtherSHA, nil, projectmemory.ErrChanged),
		memoryDelete(memoryFiles, memoryNoteSHA, nil, nil),
		memoryDelete(noMemoryFiles, memoryNoteSHA, unknown, projectmemory.ErrNoFile),
		memoryDelete(memoryFileLinked, memoryOtherSHA, nil, projectmemory.ErrChanged),

		// The agent machinery's start (qits-3344).
		call(reconcile, signedIn, "startAgentWorktree", "", []string{"commandId", "sessionId", "resumed", "launched"},
			func(ctx context.Context, c agents.DaemonClient, row int64, _ uuid.UUID) error {
				o, detail := c.Start(ctx, row, start(nil))
				if o != daemonhost.OutcomeOK {
					return fmt.Errorf("the start came to %s: %s", o, detail)
				}
				return nil
			}),
		call(reconcile, nobodySignedIn, "startAgentWorktree", "", nil,
			func(ctx context.Context, c agents.DaemonClient, row int64, _ uuid.UUID) error {
				o, _ := c.Start(ctx, row, start(nil))
				return want(o, daemonhost.OutcomeRefused)
			}),
		call(reconcile, sessionFilesGone, "startAgentWorktree", "", []string{"error"},
			func(ctx context.Context, c agents.DaemonClient, row int64, _ uuid.UUID) error {
				req := start(ptr(lostSession))
				req.Restorable = true
				status, err := c.StartOnce(ctx, row, req)
				if err == nil && status != 409 {
					err = fmt.Errorf("the restorable start answered %d", status)
				}
				return err
			}),

		// The cleanup checks: the agent machinery's, and the lifecycle's (qits-3341).
		cleanup(signedIn, false, true, false, false),
		cleanup(agentBusy, true, false, true, true),
		cleanup(agentRunning, true, false, true, false),
		cleanup(uncommittedWork, true, false, false, false),
		contracts.GoldenRow{Trigger: contracts.OnOperation("deleteWorkspaceContainer"), State: uncommittedWork,
			OperationID: "agentCleanupCheck", Variant: "(lifecycle)", Client: daemonClient, Query: whole, Consumes: cleanupCheck,
			Call: func(ctx context.Context, base string, rec contracts.Operation) error {
				host, row := daemonAt(t, base, rec.Params["workspaceRowId"])
				a := lifecycle.DaemonWire{Host: host}.CleanupCheck(ctx, row, rec.Params["agentId"], true)
				if !a.Found || a.Check.Clean {
					return fmt.Errorf("the cleanup check read %+v", a)
				}
				return nil
			}},
		contracts.GoldenRow{Trigger: contracts.OnOperation("deleteWorkspaceContainer"), State: signedIn,
			OperationID: "agentCleanupCheck", Variant: "(lifecycle)", Client: daemonClient, Query: whole, Consumes: unknown, Exact: byCode,
			Call: func(ctx context.Context, base string, rec contracts.Operation) error {
				host, row := daemonAt(t, base, rec.Params["workspaceRowId"])
				if a := (lifecycle.DaemonWire{Host: host}).CleanupCheck(ctx, row, rec.Params["agentId"], true); !a.UnknownAgent {
					return fmt.Errorf("the cleanup check of an unknown agent read %+v", a)
				}
				return nil
			}},

		// A worker's, whose workspace ends with it (qits-5421).
		wholeCheck(uncommittedWork, false, cleanupCheck),
		wholeCheck(signedIn, true, unknown),

		// An ad-hoc agent's harness, looked for after a new connection (qits-4755).
		harness(agentRunning, daemonhost.OutcomeOK, []string{"harnessRunning", "commandId", "sessionId"}),
		harness(signedIn, daemonhost.OutcomeUnknownAgent, unknown),

		// The agent verbs.
		turn(agentRunning, daemonhost.OutcomeOK, nil),
		turn(signedIn, daemonhost.OutcomeUnknownAgent, unknown),
		// A message with an id, whose answer says that the session took it (qits-4749).
		call(reconcile, messageTaken, "deliverAgentTurn", "", []string{"state", "takenAt"},
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				o, state, at := c.Say(ctx, row, agent, uuid.MustParse("00000000-0000-4000-8000-0000000000b1"), "Carry on.")
				if o != daemonhost.OutcomeOK || state != "TAKEN" || at.IsZero() {
					return fmt.Errorf("the message came to %s, %q at %s", o, state, at)
				}
				return nil
			}),
		entity(agentRunning, daemonhost.OutcomeOK, nil),
		entity(signedIn, daemonhost.OutcomeUnknownAgent, unknown),
		// An ad-hoc agent's session name (qits-5063).
		sessionName(adhocRunning, daemonhost.OutcomeOK, nil),
		sessionName(signedIn, daemonhost.OutcomeUnknownAgent, unknown),
		call(contracts.OnOperation("interruptAgent"), agentRunning, "interruptAgent", "", nil,
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				o, detail := c.Interrupt(ctx, row, agent)
				if o != daemonhost.OutcomeOK {
					return fmt.Errorf("the interrupt came to %s: %s", o, detail)
				}
				return nil
			}),
		yield(contracts.OnOperation("stopAgent")),
		yield(contracts.OnOperation("restartAgent")),
		// A new conversation: the old session ends at rest alone, and the start begins an empty one (qits-5513).
		clearGoal(agentRunning, "CLEARED", []string{"state"}),
		clearGoal(signedIn, "", unknown),
		yieldIdle(agentAtRest, ""),
		yieldIdle(agentInATurn, "WORKING"),
		yieldIdle(backgroundShell, "BACKGROUND_WORK"),
		yieldIdle(agentInADialog, "DIALOG"),
		yieldIdle(halfTypedPrompt, "DRAFT"),
		yieldIdle(agentStarting, "STARTING"),
		yieldIdle(inputLineTaken, "LINE_BUSY"),
		yieldIdle(inAnotherSession, "OTHER_SESSION"),
		call(reconcile, harnessStopped, "startAgentWorktree", "", []string{"commandId", "sessionId", "resumed", "launched"},
			func(ctx context.Context, c agents.DaemonClient, row int64, agent uuid.UUID) error {
				o, detail := c.Start(ctx, row, agents.StartRequest{AgentID: agent.String(), Standing: true, Harness: "CLAUDE",
					Env: map[string]string{}, Surface: "project.agent", NewSession: true})
				if o != daemonhost.OutcomeOK {
					return fmt.Errorf("the start came to %s: %s", o, detail)
				}
				return nil
			}),
		remove(reconcile, agentRunning, "", false, daemonhost.OutcomeOK, nil),
		remove(reconcile, signedIn, "", false, daemonhost.OutcomeUnknownAgent, unknown),
		remove(reconcile, agentBusy, "", false, daemonhost.OutcomeBusy, cleanupCheck),
		remove(reconcile, uncommittedWork, "", false, daemonhost.OutcomeRefused, cleanupCheck),
		remove(contracts.OnOperation("discardAgent"), worktreeFiles, "(forced)", true, daemonhost.OutcomeOK, nil),

		// The session restore (qits-3345).
		contracts.GoldenRow{Trigger: reconcile, State: sessionFilesGone, OperationID: "restoreAgentSessionFile",
			Client: daemonClient,
			Call: func(ctx context.Context, base string, rec contracts.Operation) error {
				host, row := daemonAt(t, base, rec.Params["workspaceRowId"])
				status := transcripthost.DaemonUpload(host.Client, row, uuid.MustParse(rec.Params["agentId"]))(ctx,
					transcripthost.SessionFilesChunk{SessionID: lostSession, File: "main", Offset: 0, Data: "{\"type\":\"user\"}\n", Last: true})
				if status != 200 {
					return fmt.Errorf("the upload answered %d", status)
				}
				return nil
			}},
	)
}

// daemonAt runs the service's daemon wire for one workspace row (the recording's workspaceRowId),
// with a fake daemon connected whose API is the mock at base. It answers the wire and the row.
func daemonAt(t *testing.T, base, rowID string) (*daemonhost.Host, int64) {
	t.Helper()
	env := testkit.Start(t)
	w, err := store.New(env.Deps.DB).InsertSlot(context.Background(), store.InsertSlotParams{RepositoryID: "repo-1"})
	if err != nil {
		t.Fatal(err)
	}
	if strconv.FormatInt(w.ID, 10) != rowID {
		t.Fatalf("the workspace row is %d, the recording names %s", w.ID, rowID)
	}
	target, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	d := &daemontest.Daemon{Base: env.URL, WorkspaceID: rowID, Bearer: env.Idp.Mint(t, "qits:system"),
		API: httputil.NewSingleHostReverseProxy(target)}
	d.Connect(t)
	d.Next(t)
	return env.Deps.Daemons, w.ID
}
