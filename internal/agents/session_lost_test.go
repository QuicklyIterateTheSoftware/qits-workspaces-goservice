package agents_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestUnexpectedSessionSwitchLogsError(t *testing.T) {
	var logs safeBuf
	e := newEnvWith(t, func(s *agents.Service) {
		s.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	id, slot := e.placed("w-switch", "start")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.Harness = apigen.AgentHarnessAgy.String()
		a.SessionID = nil
	})
	cmdID := deref(e.row(id).CommandID)
	idle, hook := apigen.AgentActivityStateIdle.String(), "Stop"

	// First session reported: no error.
	e.sent(slot, daemonproto.AgentActivity{
		AgentID: ptr(id), CommandID: ptr(cmdID), SessionID: ptr("sess-1"),
		State: &idle, HookEvent: &hook, AwaitingInput: ptr(true), At: time.Now().UnixMilli(),
	})
	if strings.Contains(logs.String(), "an agent lost its conversation") {
		t.Fatalf("unexpected error on first session:\n%s", logs.String())
	}

	// Same session again: no error.
	e.sent(slot, daemonproto.AgentActivity{
		AgentID: ptr(id), CommandID: ptr(cmdID), SessionID: ptr("sess-1"),
		State: &idle, HookEvent: &hook, AwaitingInput: ptr(true), At: time.Now().UnixMilli(),
	})
	if strings.Contains(logs.String(), "an agent lost its conversation") {
		t.Fatalf("unexpected error on same session:\n%s", logs.String())
	}

	// Silent mid-harness switch to another conversation: ERROR + audit.
	e.sent(slot, daemonproto.AgentActivity{
		AgentID: ptr(id), CommandID: ptr(cmdID), SessionID: ptr("sess-2"),
		State: &idle, HookEvent: &hook, AwaitingInput: ptr(true), At: time.Now().UnixMilli(),
	})
	out := logs.String()
	for _, want := range []string{
		"level=ERROR",
		"an agent lost its conversation",
		"agent=" + id,
		"harness=AGY",
		"previousSession=sess-1",
		"session=sess-2",
		"sameCommand=true",
		"cause=session_changed",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in log:\n%s", want, out)
		}
	}
	if got := deref(e.row(id).SessionID); got != "sess-2" {
		t.Fatalf("SessionID = %q, want sess-2", got)
	}
}

func TestUnresumedLaunchLogsErrorOnceAndClearsStaleSession(t *testing.T) {
	var logs safeBuf
	e := newEnvWith(t, func(s *agents.Service) {
		s.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	id, slot := e.placed("w-unresumed", "start")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.Harness = apigen.AgentHarnessAgy.String()
		a.SessionID = ptr("sess-old")
	})

	// Simulate reconnect and daemon launching unresumed with nil sessionId (AGY/Kimi missing files).
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.path == daemonhost.AgentWorktrees && c.method == http.MethodPost {
			return answer(200, `{"commandId":"cmd-new","launched":true,"resumed":false}`), nil
		}
		return nil, nil
	})
	e.svc.Listener().DaemonDisconnected(slot)
	e.idle()
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.idle()
	e.pass()

	out := logs.String()
	for _, want := range []string{
		"level=ERROR",
		"an agent lost its conversation",
		"agent=" + id,
		"previousSession=sess-old",
		"session=\"\"",
		"cause=unresumed_launch",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in log:\n%s", want, out)
		}
	}
	if got := e.row(id).SessionID; got != nil {
		t.Fatalf("expected stale SessionID cleared to nil, got %q", *got)
	}

	// First hook of the new session sets SessionID without double-reporting.
	idle, hook := apigen.AgentActivityStateIdle.String(), "Stop"
	e.sent(slot, daemonproto.AgentActivity{
		AgentID: ptr(id), CommandID: ptr("cmd-new"), SessionID: ptr("sess-new"),
		State: &idle, HookEvent: &hook, AwaitingInput: ptr(true), At: time.Now().UnixMilli(),
	})
	if count := strings.Count(logs.String(), "an agent lost its conversation"); count != 1 {
		t.Fatalf("expected 1 lost-conversation error (no double-report), got %d:\n%s", count, logs.String())
	}
	if got := deref(e.row(id).SessionID); got != "sess-new" {
		t.Fatalf("SessionID = %q, want sess-new", got)
	}

	// Normal resume (resumed: true, same session): no error.
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.path == daemonhost.AgentWorktrees && c.method == http.MethodPost {
			return answer(200, `{"commandId":"cmd-resumed","sessionId":"sess-new","launched":true,"resumed":true}`), nil
		}
		return nil, nil
	})
	e.svc.Listener().DaemonDisconnected(slot)
	e.idle()
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.idle()
	e.pass()
	if count := strings.Count(logs.String(), "an agent lost its conversation"); count != 1 {
		t.Fatalf("normal resume must not log error, got %d:\n%s", count, logs.String())
	}

	// Unresumed Claude launch returning a different pinned sessionId: logs error with both IDs.
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.path == daemonhost.AgentWorktrees && c.method == http.MethodPost {
			return answer(200, `{"commandId":"cmd-pinned","sessionId":"sess-pinned","launched":true,"resumed":false}`), nil
		}
		return nil, nil
	})
	e.svc.Listener().DaemonDisconnected(slot)
	e.idle()
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.idle()
	e.pass()
	out = logs.String()
	if count := strings.Count(out, "an agent lost its conversation"); count != 2 {
		t.Fatalf("expected 2 lost-conversation errors, got %d:\n%s", count, out)
	}
	if !strings.Contains(out, "previousSession=sess-new session=sess-pinned cause=unresumed_launch") {
		t.Fatalf("expected pinned session change in log:\n%s", out)
	}
}

func TestIntentionalEndSessionAndAdhocClearLogNoLostConversationError(t *testing.T) {
	t.Run("intentional EndSession", func(t *testing.T) {
		var logs safeBuf
		d := &desk{
			env: newEnvWith(t, func(s *agents.Service) {
				s.Log = slog.New(slog.NewTextHandler(&logs, nil))
			}),
			h: &harnesses{running: map[string]string{}, last: map[string]string{}, heard: map[string][]string{}},
		}
		d.daemon.on(func(c call) (*daemonhost.Answer, error) {
			if c.path == daemonhost.AgentWorktrees && c.method == http.MethodPost && c.body["newSession"] == true {
				return answer(200, `{"commandId":"cmd-fresh","sessionId":"session-fresh","launched":true,"resumed":false}`), nil
			}
			return d.h.answer(c)
		})
		up, slot := d.wantedUp(wantDesk())
		d.slot, d.id = slot, uuid.MustParse(up["desk"].AgentID)
		d.rests(time.Hour)

		d.ends(oldSession, time.Minute)
		d.pass()
		d.inNew("session-fresh")
		if strings.Contains(logs.String(), "an agent lost its conversation") {
			t.Fatalf("intentional EndSession must not log lost conversation:\n%s", logs.String())
		}
	})

	t.Run("ad-hoc /clear", func(t *testing.T) {
		var logs safeBuf
		e := newEnvWith(t, func(s *agents.Service) {
			adhocProject(s)
			s.Log = slog.New(slog.NewTextHandler(&logs, nil))
		})
		a := e.runningAdhoc("adhoc-one", func(r *agents.AdhocRequest) {
			r.Harness = apigen.AgentHarnessAgy.String()
		})
		w := a.Workspace.ID
		cmdID := deref(e.row(a.AgentID).CommandID)
		e.setAgent(a.AgentID, func(row *store.AgentWorktree) {
			row.SessionID = ptr("adhoc-sess-1")
		})
		idle, hook := apigen.AgentActivityStateIdle.String(), "Stop"
		e.sent(w, daemonproto.AgentActivity{
			AgentID: ptr(a.AgentID), CommandID: ptr(cmdID), SessionID: ptr("adhoc-sess-2"),
			State: &idle, HookEvent: &hook, AwaitingInput: ptr(true), At: time.Now().UnixMilli(),
		})
		if strings.Contains(logs.String(), "an agent lost its conversation") {
			t.Fatalf("ad-hoc /clear must not log lost conversation:\n%s", logs.String())
		}
		if got := deref(e.row(a.AgentID).SessionID); got != "adhoc-sess-2" {
			t.Fatalf("ad-hoc SessionID = %q, want adhoc-sess-2", got)
		}
		// Unresumed restart of ad-hoc agent also logs no error.
		e.daemon.on(func(c call) (*daemonhost.Answer, error) {
			if c.path == daemonhost.AgentWorktrees && c.method == http.MethodPost {
				return answer(200, fmt.Sprintf(`{"commandId":"cmd-adhoc-2","sessionId":"adhoc-sess-3","launched":true,"resumed":false}`)), nil
			}
			return nil, nil
		})
		e.svc.Listener().DaemonDisconnected(w)
		e.idle()
		e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: w})
		e.idle()
		e.pass()
		if strings.Contains(logs.String(), "an agent lost its conversation") {
			t.Fatalf("ad-hoc unresumed start must not log lost conversation:\n%s", logs.String())
		}
	})
}

func TestSessionCollisionRefusesToOverwriteActiveSession(t *testing.T) {
	var logs safeBuf
	e := newEnvWith(t, func(s *agents.Service) {
		s.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	ownerID, _ := e.placed("w-desk", "desk")
	e.setAgent(ownerID, func(a *store.AgentWorktree) {
		a.Harness = apigen.AgentHarnessAgy.String()
		a.SessionID = ptr("sess-desk")
	})

	workerID, workerSlot := e.placed("w-worker", "worker")
	e.setAgent(workerID, func(a *store.AgentWorktree) {
		a.Harness = apigen.AgentHarnessAgy.String()
		a.SessionID = ptr("sess-worker")
	})
	workerCmd := deref(e.row(workerID).CommandID)
	idle, hook := apigen.AgentActivityStateIdle.String(), "PreInvocation"

	// Worker reports desk's active session_id: must be refused without poisoning worker's SessionID.
	e.sent(workerSlot, daemonproto.AgentActivity{
		AgentID: ptr(workerID), CommandID: ptr(workerCmd), SessionID: ptr("sess-desk"),
		State: &idle, HookEvent: &hook, AwaitingInput: ptr(true), At: time.Now().UnixMilli(),
	})
	if got := deref(e.row(workerID).SessionID); got != "sess-worker" {
		t.Fatalf("worker SessionID was poisoned: got %q, want sess-worker", got)
	}
	out := logs.String()
	for _, want := range []string{
		"level=ERROR",
		"an agent reported another active agent's conversation",
		"agent=" + workerID,
		"previousSession=sess-worker",
		"session=sess-desk",
		"ownerAgent=" + ownerID,
		"cause=session_collision",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in log:\n%s", want, out)
		}
	}
	if strings.Contains(out, "an agent lost its conversation") {
		t.Fatalf("collision must not also log session_changed:\n%s", out)
	}

	// Once the other agent is REMOVED, reporting that session_id is no longer a collision.
	e.setAgent(ownerID, func(a *store.AgentWorktree) {
		a.State = apigen.AgentStateRemoved.String()
	})
	e.sent(workerSlot, daemonproto.AgentActivity{
		AgentID: ptr(workerID), CommandID: ptr(workerCmd), SessionID: ptr("sess-desk"),
		State: &idle, HookEvent: &hook, AwaitingInput: ptr(true), At: time.Now().UnixMilli(),
	})
	if got := deref(e.row(workerID).SessionID); got != "sess-desk" {
		t.Fatalf("after owner removed, SessionID = %q, want sess-desk", got)
	}
}
