package lifecycle_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/toggles"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

var tokenKinds = []string{lifecycle.TokenWork, lifecycle.TokenAdhoc, lifecycle.TokenRoom, lifecycle.TokenUIBuilder,
	lifecycle.TokenDeveloper, lifecycle.TokenContainer, lifecycle.TokenDesk}

func TestTheProjectClaimGoesByTheKindOfTheToken(t *testing.T) {
	var on atomic.Value // the kind that is on
	var status atomic.Int32
	var origins []string
	on.Store("")
	status.Store(http.StatusOK)
	hang, asked := make(chan struct{}), make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/toggles/api/toggle/workspaces-tokens-without-project/boolean" {
			t.Errorf("asked %s", r.URL.Path)
		}
		if status.Load() == 0 {
			asked <- struct{}{}
			<-hang
			return
		}
		origins = append(origins, r.Header.Get(httpx.HeaderOrigin))
		w.WriteHeader(int(status.Load()))
		// Also beside an error: the status decides.
		value := "false"
		if of := r.Header.Get(httpx.HeaderOnBehalfOf); of != "" && of == on.Load() {
			value = "true"
		}
		_, _ = w.Write([]byte(value))
	}))
	defer srv.Close()
	defer close(hang)
	opts := lifecycle.ProjectClaimOptions(bearer{})
	opts.URL, opts.AllowedHosts = srv.URL, []string{srv.URL}
	c, err := toggles.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	without := lifecycle.TokensWithoutProject(c, slog.New(slog.NewTextHandler(&said, nil)))
	request := httpx.With(ctx, httpx.Incoming{OnBehalfOf: "alice", OriginTraceID: "0af7651916cd43dd8448eb211c80319c"})
	for _, kind := range tokenKinds {
		on.Store(kind)
		for _, other := range tokenKinds {
			if got := without.For(request, other); got != (other == kind) {
				t.Errorf("with %s on, %s is %v", kind, other, got)
			}
		}
		// Off at once: no answer is kept, here or for the chain.
		on.Store("")
		if without.For(request, kind) {
			t.Errorf("%s stays on", kind)
		}
	}
	n := len(origins)
	slices.Sort(origins)
	if len(slices.Compact(origins)) != n || slices.Contains(origins, "") {
		t.Error("a chain is asked in twice, and would get its old answer")
	}
	if said.Len() != 0 {
		t.Errorf("said %s", said.String())
	}
	on.Store(lifecycle.TokenDesk)
	for _, code := range []int32{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, 0} {
		status.Store(code)
		said.Reset()
		began := time.Now()
		if without.For(request, lifecycle.TokenDesk) {
			t.Errorf("on with a %d", code)
		}
		if took := time.Since(began); took > 5*time.Second || code == 0 && len(asked) != 1 {
			t.Errorf("%d: %s, %d asked", code, took, len(asked))
		}
		if got := said.String(); strings.Count(got, "level=WARN") != 1 || strings.Count(got, "\n") != 1 || !strings.Contains(got, "kind=desk") {
			t.Errorf("%d: said %q", code, got)
		}
	}
	if lifecycle.WithoutProject(nil).For(ctx, lifecycle.TokenDesk) {
		t.Error("on without a toggle")
	}
}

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

func TestAContainersTokenGoesByItsKind(t *testing.T) {
	e := inProject(t)
	var asked []string
	on := lifecycle.TokenContainer
	e.Service.WithoutProject = func(_ context.Context, kind string) bool { asked = append(asked, kind); return kind == on }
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
	// The lease names the project as before.
	if last := e.System.Last(); last.Spec.Project != lt.ProjectID {
		t.Errorf("the lease is of %q", last.Spec.Project)
	}
	stop()
	on = lifecycle.TokenWork
	start()
	stop()
	if !slices.Equal(e.Tokens.Projects, []string{"", lt.ProjectID}) || !slices.Equal(e.Tokens.Workspaces, []string{claimOf(w), claimOf(w)}) ||
		!slices.Equal(asked, []string{lifecycle.TokenContainer, lifecycle.TokenContainer}) {
		t.Errorf("claims %q, %q, asked for %q", e.Tokens.Projects, e.Tokens.Workspaces, asked)
	}
	// The token needs no project now, but the lease does: the start fails for that, and gives the token back.
	on, e.Repos.ProjectsDown = lifecycle.TokenContainer, true
	_, _ = e.Service.Start(ctx, w.ID)
	got := row(t, e, w.ID)
	if len(e.Tokens.Minted) != 3 || got.CommissionedTokenID != nil || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() ||
		!strings.Contains(str(got.RuntimeError), "the lease spec could not be composed") {
		t.Errorf("%d minted, row %s %s", len(e.Tokens.Minted), got.RuntimeStatus, str(got.RuntimeError))
	}
	e.Repos.ProjectsDown = false
	start()
}
