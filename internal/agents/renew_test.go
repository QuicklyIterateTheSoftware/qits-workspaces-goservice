package agents_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// idleTurn makes the placed agent's turn end: it waits for its next one.
func (e *env) idleTurn(id string) {
	e.t.Helper()
	e.setAgent(id, func(a *store.AgentWorktree) { a.WaitingSince = ptr(time.Now().Truncate(time.Microsecond)) })
}

// lastStartEnv is the environment of the daemon's last start, and its session.
func (e *env) lastStart() (map[string]any, any) {
	e.t.Helper()
	starts := e.daemon.starts()
	if len(starts) == 0 {
		e.t.Fatal("no start")
	}
	last := starts[len(starts)-1]
	env, _ := last.body["env"].(map[string]any)
	return env, last.body["sessionId"]
}

func TestARenewalGivesARunningAgentANewTokenAndRestartsItOnItsSession(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-renew", "go")
	before := e.row(id)
	old := deref(before.CommissionedTokenID)
	e.idleTurn(id)
	e.daemon.forget()

	r, err := e.svc.RenewToken(ctx, uuid.MustParse(id), false, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !r.OldTokenDeleted || r.AgentID != id {
		t.Fatalf("answer %+v", r)
	}
	after := e.row(id)
	if deref(after.CommissionedTokenID) == old || deref(after.CommissionedToken) != "secret-"+id+"-2" ||
		deref(after.CommissionedTokenSubject) != "agent-"+id {
		t.Fatalf("token not renewed: %v / %v", old, deref(after.CommissionedTokenID))
	}
	if got := e.tokens.revokedIDs(); !slices.Equal(got, []string{old}) {
		t.Fatalf("revoked %v, want %v", got, old)
	}
	if len(e.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYield)) != 1 {
		t.Fatal("the harness was not stopped")
	}
	e.pass()
	env, session := e.lastStart()
	if env["QITS_TOKEN"] != "secret-"+id+"-2" || session != "session-1" {
		t.Fatalf("the next start: env token %v, session %v", env["QITS_TOKEN"], session)
	}
	if e.row(id).RunState != apigen.AgentRunStateRunning.String() || !sameSession(before.SessionID, e.row(id).SessionID) {
		t.Fatalf("after: %+v", e.row(id))
	}
}

func sameSession(a, b *string) bool { return deref(a) == deref(b) }

func TestARenewalOfABusyAgentNeedsForce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-renew-busy", "go")
	old := deref(e.row(id).CommissionedTokenID)

	// A turn running.
	_, err := e.svc.RenewToken(ctx, uuid.MustParse(id), false, "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeBusy {
		t.Fatalf("code %q", r.Code)
	}
	// Idle, but busy in the background.
	e.idleTurn(id)
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck) {
			return answer(200, `{"clean":true,"dirty":[],"unpushed":[],"inRelease":[],"busy":true}`), nil
		}
		return nil, nil
	})
	_, err = e.svc.RenewToken(ctx, uuid.MustParse(id), false, "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeBusy {
		t.Fatalf("code %q", r.Code)
	}
	if deref(e.row(id).CommissionedTokenID) != old || len(e.tokens.revokedIDs()) != 0 {
		t.Fatal("a refused renewal changed the token")
	}
	e.tokens.mu.Lock()
	n := e.tokens.commission[id]
	e.tokens.mu.Unlock()
	if n != 1 {
		t.Fatalf("a refused renewal minted: %d commissions", n)
	}

	r, err := e.svc.RenewToken(ctx, uuid.MustParse(id), true, "alice")
	if err != nil || !r.OldTokenDeleted {
		t.Fatalf("%+v %v", r, err)
	}
	if deref(e.row(id).CommissionedTokenID) == old {
		t.Fatal("not renewed")
	}
}

func TestARenewalLeavesAStoppedAgentStopped(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-renew-stopped", "go")
	if _, err := e.svc.Stop(ctx, uuid.MustParse(id), "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.daemon.forget()
	old := deref(e.row(id).CommissionedTokenID)
	r, err := e.svc.RenewToken(ctx, uuid.MustParse(id), false, "alice")
	if err != nil {
		t.Fatal(err)
	}
	e.pass()
	a := e.row(id)
	if r.RunState.String() != apigen.AgentRunStateStopped.String() || a.RunState != apigen.AgentRunStateStopped.String() || deref(a.CommissionedTokenID) == old {
		t.Fatalf("answer %s, row %s, token %v", r.RunState, a.RunState, deref(a.CommissionedTokenID))
	}
	if len(e.daemon.starts()) != 0 || len(e.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYield)) != 0 {
		t.Fatal("a STOPPED agent was started or yielded")
	}
}

func TestARenewalWhoseOldTokenCannotBeDeletedSaysSo(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-renew-revoke", "go")
	e.idleTurn(id)
	e.tokens.mu.Lock()
	e.tokens.revokeFail = true
	e.tokens.mu.Unlock()
	r, err := e.svc.RenewToken(ctx, uuid.MustParse(id), false, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if r.OldTokenDeleted || deref(e.row(id).CommissionedToken) != "secret-"+id+"-2" {
		t.Fatalf("answer %+v", r)
	}
}

func TestARenewalRefusesAnAgentWithoutATokenAndARemovedOne(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-renew-none", "go")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.CommissionedTokenID, a.CommissionedTokenSubject, a.CommissionedToken = nil, nil, nil
	})
	_, err := e.svc.RenewToken(ctx, uuid.MustParse(id), true, "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != "AGENT_NO_TOKEN" {
		t.Fatalf("code %q", r.Code)
	}
	if _, err := e.svc.Discard(ctx, uuid.MustParse(id), true, "alice"); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.RenewToken(ctx, uuid.MustParse(id), true, "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeRemoved {
		t.Fatalf("code %q", r.Code)
	}
	_, err = e.svc.RenewToken(ctx, uuid.New(), true, "alice")
	refusal(t, err, http.StatusNotFound)
}

func TestARenewalThatQitsIdpRefusesChangesNothing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-renew-idp", "go")
	e.idleTurn(id)
	old := e.row(id)
	e.tokens.mu.Lock()
	e.tokens.fail = true
	e.tokens.mu.Unlock()
	_, err := e.svc.RenewToken(ctx, uuid.MustParse(id), false, "alice")
	if r := refusal(t, err, http.StatusBadGateway); r.Code != agents.CodeTokenUnavailable {
		t.Fatalf("code %q", r.Code)
	}
	if deref(e.row(id).CommissionedToken) != deref(old.CommissionedToken) || len(e.tokens.revokedIDs()) != 0 {
		t.Fatal("a failed renewal changed the token")
	}
}

// qits-idp rotates a project-agent token in place: the renewal keeps its id,
// stores the new value and deletes nothing, which would delete the new token.
func TestARenewalOfAStandingAgentRotatesItsTokenInPlace(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sa := e.insertStanding()
	if _, err := e.q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{ID: uuid.Must(uuid.NewV7()), AgentID: sa.ID,
		EntityID: ptr("item-1"), QualifiedID: "qits-10", Archetype: "TICKET", Title: "Open", ClaimedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	e.setAgent(sa.ID.String(), func(a *store.AgentWorktree) {
		a.RunState = apigen.AgentRunStateStopped.String()
		a.CommissionedTokenID = ptr("tok-sa-qits-developer")
		a.CommissionedTokenSubject = ptr("tok-project-agent-qits-developer")
		a.CommissionedToken = ptr("secret-old")
	})
	r, err := e.svc.RenewToken(ctx, sa.ID, false, "alice")
	if err != nil {
		t.Fatal(err)
	}
	a := e.row(sa.ID.String())
	if !r.OldTokenDeleted || deref(a.CommissionedTokenID) != "tok-sa-qits-developer" || deref(a.CommissionedToken) != "secret-sa-qits-developer" {
		t.Fatalf("answer %+v, row token %v", r.OldTokenDeleted, deref(a.CommissionedTokenID))
	}
	want := []string{"refs/heads/ticket/qits-10", "refs/heads/ticket/qits-10-*"}
	e.tokens.mu.Lock()
	got, named := e.tokens.minted["qits-developer"], slices.Clone(e.tokens.named)
	e.tokens.mu.Unlock()
	if !slices.Equal(named, []string{sa.ID.String()}) {
		t.Fatalf("the new token is of the agents %q", named)
	}
	if !slices.Equal(got, want) || deref(a.GitRefs) != `["refs/heads/ticket/qits-10","refs/heads/ticket/qits-10-*"]` {
		t.Fatalf("refs passed %v, stored %v", got, deref(a.GitRefs))
	}
	if len(e.tokens.revokedIDs()) != 0 || len(e.tokens.deletedIDs()) != 0 {
		t.Fatalf("revoked %v, deleted %v", e.tokens.revokedIDs(), e.tokens.deletedIDs())
	}
	if a.RunState != apigen.AgentRunStateStopped.String() {
		t.Fatalf("run state %s", a.RunState)
	}
}

// A RUNNING agent whose daemon does not answer keeps its new token, and its
// old one is revoked all the same; the renewal answers the daemon's 503.
func TestARenewalWhoseDaemonDoesNotAnswerStillRevokesTheOldToken(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-renew-unreachable", "go")
	e.idleTurn(id)
	old := deref(e.row(id).CommissionedTokenID)
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbYield) {
			return nil, daemonhost.ErrNoTunnel
		}
		return nil, nil
	})
	_, err := e.svc.RenewToken(ctx, uuid.MustParse(id), false, "alice")
	if r := refusal(t, err, http.StatusServiceUnavailable); r.Code != agents.CodeUnreachable {
		t.Fatalf("code %q", r.Code)
	}
	if deref(e.row(id).CommissionedToken) != "secret-"+id+"-2" || !slices.Equal(e.tokens.revokedIDs(), []string{old}) {
		t.Fatalf("token %v, revoked %v", deref(e.row(id).CommissionedTokenID), e.tokens.revokedIDs())
	}
}
