package agents_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

func adminCallerOf(t *testing.T, e *env, boss agents.AdhocAgent) agents.AdhocCaller {
	t.Helper()
	row := e.row(boss.AgentID)
	if row.CommissionedTokenSubject == nil {
		t.Fatalf("admin agent %s has no commissioned token subject", boss.AgentID)
	}
	caller, ok, err := e.svc.AdhocAdminAgent(context.Background(), &auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: *row.CommissionedTokenSubject},
		ContextKind:      "workspace-admin",
		Groups:           []string{"qits:agent", "qits:admin-agent"},
	})
	if err != nil || !ok {
		t.Fatalf("AdhocAdminAgent: ok=%v err=%v", ok, err)
	}
	return caller
}

// mayReach rechecks under adhocLock that the asking admin agent is still ACTIVE,
// so a pre-fetched AdhocCaller cannot mutate anything after the admin agent is removed (qits-5891).
func TestRemovedAdminAgentCannotMutateWithStaleCaller(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	boss := e.runningAdhoc("boss", func(r *agents.AdhocRequest) { r.Admin = true })
	fox := e.runningAdhoc("fox", inWorkspace(boss.Workspace.WorkspaceID))

	caller := adminCallerOf(t, e, boss)

	if _, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), "boss", true, "alice"); err != nil {
		t.Fatalf("remove boss: %v", err)
	}

	for name, err := range map[string]error{
		"CreateAdhoc":  errOf(e.svc.CreateAdhoc(ctx, agents.AdhocRequest{Caller: caller, By: "boss", ProjectID: "qits", Name: "newbie"})),
		"StartAdhoc":   errOf(e.svc.StartAdhoc(ctx, caller, "fox", "boss")),
		"StopAdhoc":    errOf(e.svc.StopAdhoc(ctx, caller, "fox", "", "boss")),
		"RemoveAdhoc":  errOf(e.svc.RemoveAdhoc(ctx, caller, "fox", true, "boss")),
		"ResolveAdhoc": errOf(e.svc.ResolveAdhoc(ctx, caller, "fox", "boss")),
	} {
		if r := refusal(t, err, http.StatusForbidden); r.Code != agents.CodeAdhocOtherWorkspace {
			t.Errorf("%s: got %+v, want %s", name, r, agents.CodeAdhocOtherWorkspace)
		}
	}

	row := e.row(fox.AgentID)
	if row.State != apigen.AgentStateActive.String() || row.RunState != apigen.AgentRunStateRunning.String() ||
		row.PendingText != nil || row.RemovalAskedAt != nil {
		t.Errorf("refused calls changed fox: %+v", row)
	}
	if live, err := e.q.ListLiveAgentsByWorkspace(ctx, boss.Workspace.ID); err != nil || len(live) != 1 || live[0].ID.String() != fox.AgentID {
		t.Errorf("live agents changed: %+v %v", live, err)
	}
}

func TestAdhocRemovalDetailAndLog(t *testing.T) {
	ctx := context.Background()

	t.Run("direct removal by person and admin agent", func(t *testing.T) {
		var logs bytes.Buffer
		e := newEnvWith(t, func(s *agents.Service) {
			adhocProject(s)
			s.Log = slog.New(slog.NewTextHandler(&logs, nil))
		})
		boss := e.runningAdhoc("boss", func(r *agents.AdhocRequest) { r.Admin = true })
		byAgentTarget := e.runningAdhoc("by-agent", inWorkspace(boss.Workspace.WorkspaceID))
		byPersonTarget := e.runningAdhoc("by-person", inWorkspace(boss.Workspace.WorkspaceID))
		byEmptyTarget := e.runningAdhoc("by-empty", inWorkspace(boss.Workspace.WorkspaceID))
		caller := adminCallerOf(t, e, boss)

		if _, err := e.svc.RemoveAdhoc(ctx, caller, byAgentTarget.AgentID, true, "tok-boss"); err != nil {
			t.Fatalf("remove by admin agent: %v", err)
		}
		if _, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), byPersonTarget.AgentID, true, "alice"); err != nil {
			t.Fatalf("remove by person: %v", err)
		}
		if _, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), byEmptyTarget.AgentID, true, ""); err != nil {
			t.Fatalf("remove with empty by: %v", err)
		}

		gone := e.payloads(agents.EventRemoved)
		if len(gone) != 3 {
			t.Fatalf("expected 3 AgentRemoved events, got %d: %v", len(gone), gone)
		}
		if gone[0]["detail"] != "discarded by an admin agent" || gone[0]["discardedBy"] != "tok-boss" {
			t.Errorf("admin agent removal event: %v", gone[0])
		}
		if gone[1]["detail"] != "discarded by a person" || gone[1]["discardedBy"] != "alice" {
			t.Errorf("person removal event: %v", gone[1])
		}
		if gone[2]["detail"] != "discarded by a person" {
			t.Errorf("empty-by person removal event: %v", gone[2])
		}

		lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
		var removedLines []string
		for _, line := range lines {
			if strings.Contains(line, "an agent was removed:") {
				removedLines = append(removedLines, line)
			}
		}
		if len(removedLines) != 3 {
			t.Fatalf("expected 3 removal log lines, got %d:\n%s", len(removedLines), logs.String())
		}
		if !strings.Contains(removedLines[0], "an agent was removed: discarded by an admin agent") || !strings.Contains(removedLines[0], "by=tok-boss") {
			t.Errorf("admin agent removal log: %s", removedLines[0])
		}
		if !strings.Contains(removedLines[1], "an agent was removed: discarded by a person") || !strings.Contains(removedLines[1], "by=alice") {
			t.Errorf("person removal log: %s", removedLines[1])
		}
		if !strings.Contains(removedLines[2], "an agent was removed: discarded by a person") || strings.Contains(removedLines[2], " by=") {
			t.Errorf("empty-by removal log should omit by: %s", removedLines[2])
		}
	})

	t.Run("resolved removal by admin agent and person", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			byAdmin    bool
			wantDetail string
		}{
			{name: "admin agent", byAdmin: true, wantDetail: "removed by an admin agent, once it had resolved its leftover work"},
			{name: "person", byAdmin: false, wantDetail: "removed by a person, once it had resolved its leftover work"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var logs bytes.Buffer
				r := newResolving(t)
				r.svc.Log = slog.New(slog.NewTextHandler(&logs, nil))
				boss := r.runningAdhoc("boss", inWorkspace(r.a.Workspace.WorkspaceID), func(req *agents.AdhocRequest) { req.Admin = true })

				caller := agents.AdhocPerson(alice)
				by := "alice"
				wantBy := "alice"
				if tc.byAdmin {
					caller = adminCallerOf(t, r.env, boss)
					by = "tok-boss"
					wantBy = "agent:" + boss.AgentID
				}

				if _, err := r.svc.ResolveAdhoc(ctx, caller, "fox", by); err != nil {
					t.Fatalf("ResolveAdhoc: %v", err)
				}
				r.idle()
				r.pass()
				r.check.Store(resolvedCheck)
				r.works()
				r.pass()
				r.ends()
				r.quiet(r.a.AgentID, time.Minute)
				r.pass()

				gone := r.payloads(agents.EventRemoved)
				if len(gone) != 1 {
					t.Fatalf("expected 1 AgentRemoved event, got %d: %v", len(gone), gone)
				}
				if gone[0]["detail"] != tc.wantDetail || gone[0]["discardedBy"] != wantBy {
					t.Errorf("AgentRemoved event: %v, want detail=%q discardedBy=%q", gone[0], tc.wantDetail, wantBy)
				}
				if !strings.Contains(logs.String(), "an agent was removed: "+tc.wantDetail) || !strings.Contains(logs.String(), "by="+wantBy) {
					t.Errorf("removal log missing detail or by:\n%s", logs.String())
				}
			})
		}
	})
}
