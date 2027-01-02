package agents_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed/feedtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func TestWeeklyQuotaSweepSkipsPinnedAdhocAgent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		agyAuthed  bool
		wantTarget apigen.AgentHarness
	}{
		{name: "alt-available", agyAuthed: true, wantTarget: apigen.AgentHarnessAgy},
		{name: "handover-only", agyAuthed: false, wantTarget: apigen.AgentHarness{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newResolving(t)
			r.check.Store(resolvedCheck)
			r.svc.Handovers = fakeHandovers{text: "Handover text."}

			agyJSON := `{"harness":"AGY","harnessVersion":"1","models":[],"modelsEnumerated":false,"effortSupported":false,"effortLevels":[],"authenticated":false,"authDetail":"not signed in","probeFailed":false,"probeDetail":""}`
			if tc.agyAuthed {
				agyJSON = `{"harness":"AGY","harnessVersion":"1","models":[],"modelsEnumerated":false,"effortSupported":false,"effortLevels":[],"authenticated":true,"authDetail":"","probeFailed":false,"probeDetail":""}`
			}
			avail := `{"agents":["CLAUDE","AGY"],"defaultAgent":"CLAUDE","imageVersion":"1","reportedBy":"daemon","capabilities":[` +
				`{"harness":"CLAUDE","harnessVersion":"1","models":[],"modelsEnumerated":false,"effortSupported":false,"effortLevels":[],"authenticated":true,"authDetail":"","probeFailed":false,"probeDetail":""},` +
				agyJSON + `]}`
			r.daemon.on(func(c call) (*daemonhostAnswer, error) {
				switch {
				case c.path == "agents/available":
					return answer(200, avail), nil
				case strings.HasSuffix(c.path, "/cleanup-check"):
					return answer(200, r.check.Load().(string)), nil
				case c.body["messageId"] != nil:
					return answer(200, r.message.Load().(string)), nil
				case c.method == http.MethodGet:
					return answer(200, `{"harnessRunning":true}`), nil
				}
				return nil, nil
			})

			ctx := context.Background()
			id := uuid.MustParse(r.a.AgentID)
			aliceClaims := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: alice}, Groups: []string{"qits:admin"}}

			// Pin the agent before exceeding 97% weekly quota.
			pinned, err := r.svc.SetHarnessPinned(ctx, id, true, aliceClaims, alice)
			if err != nil || !pinned.HarnessPinned {
				t.Fatalf("pin: %+v err=%v", pinned.HarnessPinned, err)
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			if _, err := r.q.InsertProviderQuota(ctx, store.InsertProviderQuotaParams{
				Harness:     apigen.AgentHarnessClaude.String(),
				QuotaGroup:  "",
				QuotaWindow: apigen.QuotaWindowWeekly.String(),
				UsedPercent: 98.5,
				ResetsAt:    ptr(now.Add(4 * time.Hour)),
				ReportedAt:  now,
				SessionID:   "s1",
				AgentID:     id,
			}); err != nil {
				t.Fatal(err)
			}

			// Sweep must skip the pinned agent.
			r.pass()
			if v := r.adhocOf(r.a.AgentID); v.Transition != nil {
				t.Fatalf("pinned agent triggered automatic transition: %+v", v.Transition)
			}

			// Unpinning re-enables the weekly-quota sweep on the next pass.
			unpinned, err := r.svc.SetHarnessPinned(ctx, id, false, aliceClaims, alice)
			if err != nil || unpinned.HarnessPinned {
				t.Fatalf("unpin: %+v err=%v", unpinned.HarnessPinned, err)
			}
			r.pass()
			v := r.adhocOf(r.a.AgentID)
			if v.Transition == nil || !v.Transition.Automatic ||
				v.Transition.Status != apigen.AgentTransitionStatusHandover ||
				v.Transition.TargetHarness != tc.wantTarget {
				t.Fatalf("after unpin: got transition %+v, want automatic HANDOVER target=%q", v.Transition, tc.wantTarget)
			}
		})
	}
}

func TestManualTransitionAllowedOnPinnedAdhocAgentAndReplacementStartsUnpinned(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)
	r.svc.Handovers = fakeHandovers{text: "Manual transition from pinned agent."}

	ctx := context.Background()
	oldID := uuid.MustParse(r.a.AgentID)
	aliceClaims := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: alice}, Groups: []string{"qits:admin"}}

	if _, err := r.svc.SetHarnessPinned(ctx, oldID, true, aliceClaims, alice); err != nil {
		t.Fatal(err)
	}

	// Start manual transition and cancel it: departing agent stays pinned.
	if _, err := r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), aliceClaims, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "manual", alice); err != nil {
		t.Fatalf("manual transition on pinned agent: %v", err)
	}
	if _, err := r.svc.CancelAdhocTransition(ctx, agents.AdhocPerson(alice), "fox"); err != nil {
		t.Fatal(err)
	}
	if v, err := r.svc.Get(ctx, oldID); err != nil || !v.HarnessPinned {
		t.Fatalf("after cancelled manual transition: harnessPinned=%v err=%v", v.HarnessPinned, err)
	}

	// Start manual transition again and let it complete.
	if _, err := r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), aliceClaims, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "manual", alice); err != nil {
		t.Fatalf("second manual transition on pinned agent: %v", err)
	}
	r.pass()
	r.works()
	r.ends()
	r.pass()

	oldView, err := r.svc.Get(ctx, oldID)
	if err != nil {
		t.Fatal(err)
	}
	if oldView.State != apigen.AgentStateRemoved || !oldView.HarnessPinned {
		t.Fatalf("departing agent: state=%s harnessPinned=%v, want REMOVED + true", oldView.State, oldView.HarnessPinned)
	}
	if oldView.Transition == nil || oldView.Transition.Status != apigen.AgentTransitionStatusCompleted || oldView.Transition.ReplacementAgentID == "" {
		t.Fatalf("departing transition = %+v", oldView.Transition)
	}

	replID := uuid.MustParse(oldView.Transition.ReplacementAgentID)
	replView, err := r.svc.Get(ctx, replID)
	if err != nil {
		t.Fatal(err)
	}
	if replView.HarnessPinned {
		t.Fatalf("replacement agent should start unpinned, got harnessPinned=true")
	}
}

func TestSetHarnessPinnedNotifiesFeedOnChange(t *testing.T) {
	r := newResolving(t)
	pages, live := feedtest.Listen(t)
	r.svc.Feed = pages

	ctx := context.Background()
	id := uuid.MustParse(r.a.AgentID)
	aliceClaims := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: alice}, Groups: []string{"qits:admin"}}

	// Pinning changes false -> true: emits live feed update.
	if _, err := r.svc.SetHarnessPinned(ctx, id, true, aliceClaims, alice); err != nil {
		t.Fatal(err)
	}
	live.Hears(id.String())
	live.Forget()

	// Unpinning changes true -> false: emits live feed update.
	if _, err := r.svc.SetHarnessPinned(ctx, id, false, aliceClaims, alice); err != nil {
		t.Fatal(err)
	}
	live.Hears(id.String())
}
