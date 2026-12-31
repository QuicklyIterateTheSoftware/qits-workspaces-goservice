package lifecycle_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

// Without a project a token's body lacks the claim, and is else as it was. A blank claim would be refused.
func TestATokenWithoutAProjectLacksTheClaimAlone(t *testing.T) {
	var last []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(r.Body)
		last = buf.Bytes()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"tokenId":"t","token":"v","subject":"s"}`))
	}))
	defer srv.Close()
	c := &lifecycle.TokenClient{IdpURL: srv.URL + "/idp", HTTP: srv.Client()}
	refs := []string{"refs/heads/ticket/qits-1"}
	mints := map[string]struct {
		mint func(project string) (lifecycle.Token, error)
		body string // with the project p1
	}{
		"container": {func(p string) (lifecycle.Token, error) { return c.Commission(ctx, 7, p, "acme/invoices/ws-7") },
			`{"contextKind":"workspace","contextId":"7","claims":{"project":"p1","workspace":"acme/invoices/ws-7"},"gitRefs":[]}`},
		"agent": {func(p string) (lifecycle.Token, error) { return c.CommissionAgent(ctx, "a1", p, refs, false, "") },
			`{"contextKind":"workspace","contextId":"agent-a1","claims":{"agent":"a1","agent_id":"a1","project":"p1"},"gitRefs":["refs/heads/ticket/qits-1"]}`},
		"admin agent": {func(p string) (lifecycle.Token, error) { return c.CommissionAgent(ctx, "a1", p, refs, true, "") },
			`{"contextKind":"workspace-admin","contextId":"agent-a1","claims":{"agent":"a1","agent_id":"a1","project":"p1"},"gitRefs":["refs/heads/ticket/qits-1"]}`},
		"a person's agent": {func(p string) (lifecycle.Token, error) { return c.CommissionAgent(ctx, "a1", p, refs, true, "u1") },
			`{"contextKind":"workspace-admin","contextId":"agent-a1","claims":{"agent":"a1","agent_id":"a1","project":"p1"},"gitRefs":["refs/heads/ticket/qits-1"],"userId":"u1"}`},
		"standing agent": {func(p string) (lifecycle.Token, error) {
			return c.CommissionStandingAgent(ctx, "a1", "acme", p, "dev", refs)
		}, `{"contextKind":"project-agent","contextId":"acme-dev","claims":{"agent_id":"a1","project":"p1"},"gitRefs":["refs/heads/ticket/qits-1"]}`},
		"room": {func(p string) (lifecycle.Token, error) {
			return c.CommissionProjectAgent(ctx, "a1", "refinement", "8", p, "qits-9")
		}, `{"contextKind":"refinement","contextId":"8","claims":{"agent_id":"a1","entity":"qits-9","project":"p1"},"gitRefs":[]}`},
	}
	for _, kind := range []string{"desk-delivery", "desk-session", "named-agent"} {
		mints[kind] = struct {
			mint func(project string) (lifecycle.Token, error)
			body string
		}{func(p string) (lifecycle.Token, error) { return c.CommissionProjectAgent(ctx, "a1", kind, "p1", p, "") },
			`{"contextKind":"` + kind + `","contextId":"p1","claims":{"agent_id":"a1","project":"p1"},"gitRefs":[]}`}
	}
	for name, m := range mints {
		if _, err := m.mint("p1"); err != nil || string(last) != m.body {
			t.Errorf("%s: %s, want %s (%v)", name, last, m.body, err)
		}
		want := strings.NewReplacer(`,"project":"p1"`, "", `"project":"p1",`, "").Replace(m.body)
		if _, err := m.mint(""); err != nil || string(last) != want || !json.Valid(last) {
			t.Errorf("%s without a project: %s, want %s (%v)", name, last, want, err)
		}
	}
}

func TestAContainersTokenNamesNoProject(t *testing.T) {
	e := inProject(t)
	e.PlaceOn(t, lt.NodeNas)
	w := slot(t, e)
	start := func() {
		t.Helper()
		if _, err := e.Service.Start(ctx, w.ID); err != nil {
			t.Fatal(err)
		}
	}
	stop := func() {
		t.Helper()
		if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
			t.Fatal(err)
		}
	}
	start()
	// The container carries the project as before.
	if puts := e.Nodes.WorkspacePuts(); len(puts) != 1 || puts[0].Request.Environment["QITS_WORKSPACE_DAEMON_PROJECT_ID"] != lt.ProjectID {
		t.Errorf("the container is of %+v", puts)
	}
	stop()
	if !slices.Equal(e.Tokens.Projects, []string{""}) || !slices.Equal(e.Tokens.Workspaces, []string{claimOf(w)}) {
		t.Errorf("claims %q, %q", e.Tokens.Projects, e.Tokens.Workspaces)
	}
	// The token needs no project now, but the container spec does: the start fails for that, and gives the token back.
	e.Repos.ProjectsDown = true
	_, _ = e.Service.Start(ctx, w.ID)
	got := row(t, e, w.ID)
	if len(e.Tokens.Minted) != 2 || got.CommissionedTokenID != nil || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() ||
		!strings.Contains(str(got.RuntimeError), "the lease spec could not be composed") {
		t.Errorf("%d minted, row %s %s", len(e.Tokens.Minted), got.RuntimeStatus, str(got.RuntimeError))
	}
	e.Repos.ProjectsDown = false
	start()
}
