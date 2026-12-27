package agents_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// heldSessions is a transcript store that holds every session, and gives it back to the daemon by calling back.
type heldSessions struct {
	back func(row int64, session string)
}

func (heldSessions) Holds(context.Context, uuid.UUID, string) bool { return true }

func (h heldSessions) Restore(_ context.Context, row int64, _ uuid.UUID, session string) (bool, string) {
	h.back(row, session)
	return true, ""
}

// An agent whose container got another session volume goes on in its session: the daemon misses the file, the
// held copy goes there, and the second start resumes it. So it is when the volume of a project's workspaces
// changes, and when this service goes back to the version before (qits-5404). Only Claude's comes back:
// another harness starts anew.
func TestASessionComesBackOnAnotherVolume(t *testing.T) {
	for harness, starts := range map[apigen.AgentHarness]int{apigen.AgentHarnessClaude: 2, apigen.AgentHarnessKimi: 1, apigen.AgentHarnessAgy: 1} {
		volume := map[string]bool{} // the sessions on the new one
		restored := 0
		e := newEnvWith(t, func(s *agents.Service) {
			s.Sessions = heldSessions{func(_ int64, session string) { restored++; volume[session] = true }}
		})
		e.daemon.on(func(c call) (*daemonhostAnswer, error) {
			session, _ := c.body["sessionId"].(string)
			if c.method == "POST" && c.path == "agent-worktrees" && c.body["restorable"] == true && !volume[session] {
				return answer(409, `{"error":"session-missing"}`), nil
			}
			return nil, nil
		})
		d := e.dispatch("w-1", "Go.")
		e.setAgent(d.Agent.AgentID, func(a *store.AgentWorktree) {
			s := "11111111-1111-1111-1111-111111111111"
			a.SessionID, a.Harness = &s, harness.String()
		})
		e.up(*d.Agent.WorkspaceRowID)
		e.pass()
		got := e.daemon.starts()
		if len(got) != starts || restored != starts-1 {
			t.Fatalf("%s: %d starts, %d restored", harness, len(got), restored)
		}
		last := got[len(got)-1].body
		if last["sessionId"] != "11111111-1111-1111-1111-111111111111" || last["restorable"] == true {
			t.Errorf("%s: the last start is %+v", harness, last)
		}
	}
}
