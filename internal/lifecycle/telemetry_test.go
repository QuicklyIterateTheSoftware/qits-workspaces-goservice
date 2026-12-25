package lifecycle_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A workspace's own telemetry (qits-5124): the workspace claim of its token,
// and the switch of its daemon.

const daemonTelemetry = "QITS_WORKSPACE_DAEMON_TELEMETRY"

// inProject is a lifecycle whose repository's project has a slug.
func inProject(t *testing.T) *lt.Env {
	t.Helper()
	e := lt.New(t, "")
	r := e.Repos.Byid[lt.RepoID]
	r.ProjectSlug = "acme"
	e.Repos.Byid[lt.RepoID] = r
	return e
}

func claimOf(w store.Workspace) string { return "acme/invoices/ws-" + strconv.FormatInt(w.ID, 10) }

// What qits-idp or qits-observability would refuse is left out.
func TestWorkspaceClaim(t *testing.T) {
	long := strings.Repeat("a", 128)
	for _, c := range []struct{ slug, name, want string }{
		{"qits", "qits-qits", "qits/qits-qits/ws-7"},
		{"a.b_c", "x@1:2+3", "a.b_c/x@1:2+3/ws-7"},
		{"", "qits-qits", ""},
		{"qits", "", ""},
		{"qits", "my repo", ""},
		{"qits", "größe", ""},
		{"mein projekt", "qits-qits", ""},
		{"qits", "a/b", ""},
		{"qits", "a\n", ""},
		{"qits", long, "qits/" + long + "/ws-7"},
		{"qits", long + "a", ""},
		{long, long, ""}, // each name is fine, the whole claim is over qits-idp's 256
	} {
		if got := lifecycle.WorkspaceClaim(lifecycle.Repository{ProjectSlug: c.slug, Name: c.name}, 7); got != c.want {
			t.Errorf("%q %q: %q, want %q", c.slug, c.name, got, c.want)
		}
	}
}

// Every start mints a token, and each one names the workspace: the first
// start, a start after a stop, a recreate, and every kind of slot.
func TestEveryWorkspaceTokenNamesItsWorkspace(t *testing.T) {
	e := inProject(t)
	w, _ := started(t, e)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e.Service.ReconcileLeases(ctx)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Recreate(ctx, w.ID, "", "alice"); err != nil {
		t.Fatal(err)
	}
	want := []string{claimOf(w), claimOf(w), claimOf(w)}
	standing, err := e.Service.CreateStandingSlot(ctx, lt.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	project, err := e.Service.CreateProjectSlot(ctx, lt.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	adhoc := adhocSlot(t, e)
	if _, err := e.Service.StartAdhoc(ctx, adhoc.ID); err != nil {
		t.Fatal(err)
	}
	want = append(want, claimOf(standing), claimOf(project), claimOf(adhoc))
	if !slices.Equal(e.Tokens.Workspaces, want) {
		t.Fatalf("claims: %q, want %q", e.Tokens.Workspaces, want)
	}
}

// A workspace starts without the claim when its repository has no name for it.
func TestAWorkspaceStartsWithoutTheClaim(t *testing.T) {
	for _, c := range []struct{ slug, name string }{{"", "invoices"}, {"acme", ""}, {"acme", "my repo"}, {"acme", "größe"}} {
		e := inProject(t)
		r := e.Repos.Byid[lt.RepoID]
		r.ProjectSlug, r.Name = c.slug, c.name
		e.Repos.Byid[lt.RepoID] = r
		w := slot(t, e)
		if _, err := e.Service.Start(ctx, w.ID); err != nil {
			t.Fatal(err)
		}
		if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() || !slices.Equal(e.Tokens.Workspaces, []string{""}) {
			t.Errorf("%q %q: %s, claims %q", c.slug, c.name, got.RuntimeStatus, e.Tokens.Workspaces)
		}
	}
}

// Only the container's token states the claim: no agent's, desk's or
// refinement room's does.
func TestOnlyTheContainersTokenNamesTheWorkspace(t *testing.T) {
	var claims map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Claims map[string]string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		claims = body.Claims
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"tokenId":"t","token":"v","subject":"s"}`))
	}))
	defer srv.Close()
	c := &lifecycle.TokenClient{IdpURL: srv.URL + "/idp", HTTP: srv.Client()}
	mints := map[string]func() (lifecycle.Token, error){
		"agent":          func() (lifecycle.Token, error) { return c.CommissionAgent(ctx, "a1", "p1", nil, false) },
		"admin agent":    func() (lifecycle.Token, error) { return c.CommissionAgent(ctx, "a1", "p1", nil, true) },
		"standing agent": func() (lifecycle.Token, error) { return c.CommissionStandingAgent(ctx, "a1", "acme", "p1", "dev", nil) },
		"unnamed":        func() (lifecycle.Token, error) { return c.Commission(ctx, 7, "p1", "") },
	}
	for _, kind := range lifecycle.ProjectTokenKinds {
		mints[kind] = func() (lifecycle.Token, error) { return c.CommissionProjectAgent(ctx, "a1", kind, "c1", "p1", "") }
	}
	for name, mint := range mints {
		if _, err := mint(); err != nil {
			t.Fatal(err)
		}
		if _, ok := claims["workspace"]; ok || claims["project"] != "p1" {
			t.Errorf("%s claims %v", name, claims)
		}
	}
	if _, err := c.Commission(ctx, 7, "p1", "acme/invoices/ws-7"); err != nil || claims["workspace"] != "acme/invoices/ws-7" || claims["project"] != "p1" {
		t.Errorf("the container claims %v: %v", claims, err)
	}
}

// The switch turns the daemon's telemetry on, never on a person's own machine.
func TestTheTelemetrySwitch(t *testing.T) {
	for _, on := range []bool{false, true} {
		e := inProject(t)
		e.Service.Settings.Telemetry = on
		if _, err := e.Service.Start(ctx, slot(t, e).ID); err != nil {
			t.Fatal(err)
		}
		if got, sent := e.System.Last().Spec.Env[daemonTelemetry]; sent != on || on && got != "true" {
			t.Errorf("switch %v: sent %v %q", on, sent, got)
		}
		if _, err := e.Service.StartAdhoc(ctx, adhocSlot(t, e).ID); err != nil {
			t.Fatal(err)
		}
		l := e.System.Last()
		if _, sent := l.Spec.Env[daemonTelemetry]; sent || l.SlotType != leases.SlotAdhoc {
			t.Errorf("switch %v: a person's machine (%s) is told: %v", on, l.SlotType, sent)
		}
	}
}

// A service that comes up with the switch on, over a workspace that runs from
// before, leaves its container and its token alone, also in every sweep. The
// workspace's next own start has both.
func TestARunningWorkspaceIsLeftAlone(t *testing.T) {
	e := lt.New(t, "") // the token from before names no workspace
	w, l := started(t, e)
	settings := e.Service.Settings
	settings.Telemetry = true
	r := e.Repos.Byid[lt.RepoID]
	r.ProjectSlug = "acme"
	e.Repos.Byid[lt.RepoID] = r
	e.Service = lifecycle.New(&lifecycle.Service{Settings: settings, DB: e.Service.DB, Leases: e.Service.Leases,
		Tokens: e.Tokens, Repositories: e.Repos, Registry: e.Daemons, AgentDaemons: e.Daemons, Agents: e.Agents, Bus: e.Bus})
	t.Cleanup(e.Service.Wait)

	old := time.Now().Add(-time.Hour)
	e.Tokens.Held = []lifecycle.TokenView{{TokenID: str(w.CommissionedTokenID), ContextKind: "workspace", CreatedAt: &old}}
	e.Service.ReconcileLeases(ctx)
	e.Service.ReconcileLogins(ctx)
	e.Service.RefreshStale(ctx)
	e.Service.ReapTokens(ctx)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	e.System.Snapshot(func(s *lt.System) {
		if len(s.Created) != 1 || len(s.Ends) != 0 || len(s.Refresh) != 0 {
			t.Errorf("created %d, ended %v, refreshed %v", len(s.Created), s.Ends, s.Refresh)
		}
	})
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || got.LeaseID.String() != l.ID ||
		str(got.CommissionedTokenID) != str(w.CommissionedTokenID) || len(e.Tokens.Minted) != 1 || len(e.Tokens.DeletedIDs()) != 0 {
		t.Fatalf("row %+v, minted %d, deleted %v", got, len(e.Tokens.Minted), e.Tokens.DeletedIDs())
	}

	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if e.System.Last().Spec.Env[daemonTelemetry] != "true" || !slices.Equal(e.Tokens.Workspaces, []string{"", claimOf(w)}) {
		t.Fatalf("the next start: claims %q, env %q", e.Tokens.Workspaces, e.System.Last().Spec.Env[daemonTelemetry])
	}
}
