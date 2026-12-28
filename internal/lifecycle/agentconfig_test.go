package lifecycle_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func TestAgentConfigurationClientAndComposeSpec(t *testing.T) {
	docJSON := `{
		"version": 2,
		"generatedAt": "2026-01-01T00:00:00Z",
		"surfaces": [{
			"configuration": {
				"surface": "project.agent",
				"harness": "CLAUDE",
				"model": "",
				"effort": "",
				"remoteControl": true,
				"permissionMode": "SKIP_PERMISSIONS",
				"activityTracking": true,
				"systemPrompt": "sys",
				"initialPrompt": "hello standing",
				"mcpServers": [{"server": "qits", "narrowProject": false, "narrowRepository": false, "narrowWorkspace": false, "readOnly": false, "allowedTools": []}],
				"externalMcpServers": [],
				"disabledPlugins": [],
				"shipped": false
			},
			"externalMcpServers": []
		}]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects/api/agent-configuration/document" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(docJSON))
	}))
	defer srv.Close()

	client := &lifecycle.AgentConfigurationClient{URL: srv.URL, HTTP: srv.Client()}
	res, err := client.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Document.Version != 2 {
		t.Fatalf("version = %d, want 2", res.Document.Version)
	}
	if got := res.Document.InitialPrompt("project.agent"); got != "hello standing" {
		t.Fatalf("initialPrompt = %q, want hello standing", got)
	}
	spec := lifecycle.ComposeSpec(lt.Settings(), lifecycle.Plane("example.test"),
		lifecycle.WorkspaceRow{ID: 7, WorkspaceID: "ws-7", RepositoryID: "repo-1"},
		lifecycle.RepositoryWithProject{ID: "repo-1", Name: "proj-proj", ProjectID: "proj-1"}, "", res.Raw)
	if spec.Env["QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION"] != res.Raw {
		t.Fatalf("agent config env missing or altered")
	}
	if spec.Env["QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH"] != lifecycle.AgentConfigurationPath {
		t.Fatalf("agent config path = %q, want %q", spec.Env["QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH"], lifecycle.AgentConfigurationPath)
	}
}

// The kind decides the roles at qits-idp; refused Git refs change it no more than anything else.
func TestCommissionAgentsKind(t *testing.T) {
	var asked []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		asked = append(asked, body)
		if refs, _ := body["gitRefs"].([]any); len(refs) > 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"tokenId":"t","token":"v","subject":"s"}`))
	}))
	defer srv.Close()
	tc := &lifecycle.TokenClient{IdpURL: srv.URL + "/idp", HTTP: srv.Client()}
	for admin, want := range map[bool]string{false: "workspace", true: "workspace-admin"} {
		asked = nil
		if _, err := tc.CommissionAgent(t.Context(), "a1", "p1", []string{"refs/heads/bad"}, admin, ""); err != nil {
			t.Fatal(err)
		}
		if len(asked) != 2 || asked[0]["contextKind"] != want || asked[1]["contextKind"] != want || asked[1]["contextId"] != "agent-a1" {
			t.Errorf("admin %v: %v", admin, asked)
		}
	}
	// The container's own token has no admin role, whoever is in it.
	asked = nil
	if _, err := tc.Commission(t.Context(), 7, "p1", ""); err != nil || asked[0]["contextKind"] != "workspace" {
		t.Errorf("the container's: %v %v", asked, err)
	}
}

// A qits-idp from before qits-5274 refuses the claim agent_id: every kind of agent still gets its
// token, without that claim alone. A refusal of anything else is asked no second time for it.
func TestAnAgentGetsItsTokenFromAnIdpThatKnowsNoAgentID(t *testing.T) {
	type asked struct {
		ContextKind, ContextID string
		Claims                 map[string]string
		GitRefs                []string
	}
	var asks []asked
	knows := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body asked
		_ = json.NewDecoder(r.Body).Decode(&body)
		asks = append(asks, body)
		refuse := func(why string) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_request", "error_description": why})
		}
		if _, named := body.Claims["agent_id"]; named && !knows {
			refuse(`claim "agent_id" is not grantable`)
		} else if slices.Contains(body.GitRefs, "main") {
			refuse("gitRefs[0] must start with refs/heads/")
		} else {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"tokenId":"t","token":"v","subject":"s"}`))
		}
	}))
	defer srv.Close()
	tc := &lifecycle.TokenClient{IdpURL: srv.URL + "/idp", HTTP: srv.Client()}
	for name, mint := range map[string]func() (lifecycle.Token, error){
		"agent": func() (lifecycle.Token, error) {
			return tc.CommissionAgent(t.Context(), "a1", "p1", []string{"refs/heads/x"}, false, "")
		},
		"standing": func() (lifecycle.Token, error) {
			return tc.CommissionStandingAgent(t.Context(), "a1", "qits", "p1", "developer", []string{"refs/heads/x"})
		},
		"project": func() (lifecycle.Token, error) {
			return tc.CommissionProjectAgent(t.Context(), "a1", "refinement", "7", "p1", "e1")
		},
	} {
		asks = nil
		if tok, err := mint(); err != nil || tok.ID != "t" {
			t.Fatalf("%s: %+v %v", name, tok, err)
		}
		if len(asks) != 2 || asks[0].Claims["agent_id"] != "a1" {
			t.Fatalf("%s asked %+v", name, asks)
		}
		delete(asks[0].Claims, "agent_id")
		if !reflect.DeepEqual(asks[0], asks[1]) {
			t.Errorf("%s: the second ask differs in more than agent_id: %+v", name, asks)
		}
	}
	// Refused refs and an unknown claim: the token still comes, without both.
	asks = nil
	if _, err := tc.CommissionStandingAgent(t.Context(), "a1", "qits", "p1", "developer", []string{"main"}); err != nil || len(asks[len(asks)-1].GitRefs) != 0 {
		t.Errorf("bad refs: %+v %v", asks, err)
	}
	// Refused refs alone cost no claim.
	asks, knows = nil, true
	if _, err := tc.CommissionAgent(t.Context(), "a1", "p1", []string{"main"}, false, ""); err != nil || len(asks) != 2 || asks[1].Claims["agent_id"] != "a1" {
		t.Errorf("bad refs at an idp that knows the claim: %+v %v", asks, err)
	}
}

func TestCommissionStandingAgentAndSyncGitRefs(t *testing.T) {
	var commissionReq map[string]any
	var syncPath string
	var syncBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/idp/api/tokens":
			_ = json.NewDecoder(r.Body).Decode(&commissionReq)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"tokenId": "tok-123",
				"token":   "qits_tok_secret",
				"subject": "tok-project-agent-qits-developer",
			})
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/git-refs"):
			syncPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&syncBody)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tc := &lifecycle.TokenClient{IdpURL: srv.URL + "/idp", ClientID: "ws", ClientSecret: "sec", HTTP: srv.Client()}
	tok, err := tc.CommissionStandingAgent(context.Background(), "a1", "qits", "proj-1", "developer", []string{"refs/heads/ticket/qits-1"})
	if err != nil {
		t.Fatalf("CommissionStandingAgent: %v", err)
	}
	if tok.ID != "tok-123" || tok.Subject != "tok-project-agent-qits-developer" {
		t.Fatalf("unexpected token: %+v", tok)
	}
	if commissionReq["contextKind"] != "project-agent" || commissionReq["contextId"] != "qits-developer" {
		t.Fatalf("unexpected commission body: %+v", commissionReq)
	}
	claims, _ := commissionReq["claims"].(map[string]any)
	if _, workspaceAgent := claims["agent"]; claims["project"] != "proj-1" || claims["agent_id"] != "a1" || workspaceAgent {
		t.Fatalf("unexpected claims: %+v", claims)
	}
	if err := tc.SyncTokenGitRefs(context.Background(), tok.ID, []string{"refs/heads/epic/qits-2", "refs/heads/epic/qits-2-*"}); err != nil {
		t.Fatalf("SyncTokenGitRefs: %v", err)
	}
	if syncPath != "/idp/api/tokens/tok-123/git-refs" {
		t.Fatalf("sync path = %q", syncPath)
	}
	refs, _ := syncBody["gitRefs"].([]any)
	if len(refs) != 2 || refs[0] != "refs/heads/epic/qits-2" {
		t.Fatalf("unexpected sync body: %+v", syncBody)
	}
}

func TestCreateStandingSlot(t *testing.T) {
	sys := lt.NewSystem(t)
	e := lt.New(t, sys.URL)
	w, err := e.Service.CreateStandingSlot(context.Background(), lt.RepoID)
	if err != nil {
		t.Fatalf("CreateStandingSlot: %v", err)
	}
	if !w.Standing {
		t.Fatalf("expected standing=true on created slot %d", w.ID)
	}
	got, err := store.New(e.Service.DB).GetWorkspace(context.Background(), w.ID)
	if err != nil || !got.Standing {
		t.Fatalf("persisted slot standing=%v err=%v", got.Standing, err)
	}
}

// Only the project's own workspace asks for a slot no other may take (qits-4851).
func TestOnlyAProjectSlotAsksForReservedCapacity(t *testing.T) {
	sys := lt.NewSystem(t)
	e := lt.New(t, sys.URL)
	ctx := context.Background()
	w, err := e.Service.CreateProjectSlot(ctx, lt.RepoID)
	if err != nil || !w.ProjectAgents {
		t.Fatalf("CreateProjectSlot: %+v %v", w, err)
	}
	if _, err := e.Service.CreateSlot(ctx, lt.RepoID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.CreateStandingSlot(ctx, lt.RepoID); err != nil {
		t.Fatal(err)
	}
	if len(sys.Created) != 3 || !sys.Created[0].Reserved || sys.Created[1].Reserved || sys.Created[2].Reserved {
		t.Fatalf("asked for %+v", sys.Created)
	}
	for i, want := range []string{"release", "", ""} {
		if got := sys.Created[i].Spec.Env["QITS_WORKSPACE_DAEMON_CHECKOUT"]; got != want {
			t.Errorf("workspace %d has checkout %q, want %q", i, got, want)
		}
	}
	if sys.Created[0].SlotType != "WORKSPACE" {
		t.Fatalf("the project's workspace asks for a %s slot", sys.Created[0].SlotType)
	}
}

// The commission reconcile reaps a project-agent token no live agent holds
// (qits-4742): a retired standing agent's, or one a failed renewal left. The
// token a live standing agent holds stays, however old, and so does a young
// orphan, which a commission may not have stored yet.
func TestReapTokensReapsOrphanProjectAgentTokensOnly(t *testing.T) {
	e := lt.New(t, "")
	ctx := context.Background()
	q := store.New(e.Service.DB)
	now := time.Now().Truncate(time.Microsecond)
	held, err := q.InsertStandingAgent(ctx, store.InsertStandingAgentParams{
		ID: uuid.Must(uuid.NewV7()), RepositoryID: lt.RepoID, ProjectSlug: ptrTo("qits"),
		AgentName: ptrTo("developer"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, QueuedAt: &now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.DB.Exec(ctx, `update agent_worktree set commissioned_token_id = 'tok-pa-held' where id = $1`, held.ID); err != nil {
		t.Fatal(err)
	}
	old, young := time.Now().Add(-time.Hour), time.Now()
	e.Tokens.Held = []lifecycle.TokenView{
		{TokenID: "tok-pa-held", ContextKind: "project-agent", ContextID: "developer", CreatedAt: &old},
		{TokenID: "tok-pa-orphan", ContextKind: "project-agent", ContextID: "retired", CreatedAt: &old},
		{TokenID: "tok-pa-young", ContextKind: "project-agent", ContextID: "reviewer", CreatedAt: &young},
	}
	if n := e.Service.ReapTokens(ctx); n != 1 || !slices.Equal(e.Tokens.DeletedIDs(), []string{"tok-pa-orphan"}) {
		t.Fatalf("reaped %d: %v", n, e.Tokens.DeletedIDs())
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestCommissionProjectAgentTakesOnlyItsKinds(t *testing.T) {
	var asked []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		asked = append(asked, body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"tokenId": "t", "token": "qits_tok_x", "subject": "s"})
	}))
	defer srv.Close()
	tc := &lifecycle.TokenClient{IdpURL: srv.URL + "/idp", ClientID: "ws", ClientSecret: "sec", HTTP: srv.Client()}

	if _, err := tc.CommissionProjectAgent(context.Background(), "a1", "refinement", "7", "proj-1", "item-1"); err != nil {
		t.Fatal(err)
	}
	claims, _ := asked[0]["claims"].(map[string]any)
	if asked[0]["contextKind"] != "refinement" || asked[0]["contextId"] != "7" || claims["project"] != "proj-1" || claims["entity"] != "item-1" ||
		claims["agent_id"] != "a1" || claims["agent"] != nil {
		t.Fatalf("commissioned %v", asked[0])
	}
	if refs, ok := asked[0]["gitRefs"].([]any); !ok || len(refs) != 0 {
		t.Fatalf("a project agent may push %v", asked[0]["gitRefs"])
	}
	for _, kind := range []string{"workspace-admin", "project-agent", "agent-container", ""} {
		if _, err := tc.CommissionProjectAgent(context.Background(), "a1", kind, "7", "proj-1", ""); err == nil {
			t.Fatalf("minted a token of kind %q", kind)
		}
	}
	if len(asked) != 1 {
		t.Fatalf("qits-idp was asked %d times", len(asked))
	}
}

// A deleted person's agent gets no token (qits-5568): the refusal is known as such, and asked no second time,
// neither later nor without the Git refs. Another 409 is no word on the person.
func TestAPersonWhoIsGone(t *testing.T) {
	const person = "00000000-0000-4000-8000-00000000ca01"
	var asked []map[string]any
	why := "no such user"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		asked = append(asked, body)
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "conflict", "error_description": why})
	}))
	defer srv.Close()
	tc := &lifecycle.TokenClient{IdpURL: srv.URL + "/idp", HTTP: srv.Client()}
	mint := func() error {
		asked = nil
		_, err := tc.CommissionAgent(t.Context(), "a1", "p1", []string{"refs/heads/x"}, true, person)
		return err
	}
	if err := mint(); !errors.Is(err, lifecycle.ErrPersonGone) || len(asked) != 1 || asked[0]["userId"] != person {
		t.Errorf("%v, asked %v", err, asked)
	}
	why = "the subject is taken"
	if err := mint(); err == nil || errors.Is(err, lifecycle.ErrPersonGone) || !strings.Contains(err.Error(), why) {
		t.Errorf("another conflict: %v", err)
	}
}
