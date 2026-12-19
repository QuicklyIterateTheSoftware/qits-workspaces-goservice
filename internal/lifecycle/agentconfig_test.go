package lifecycle_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
		lifecycle.Repository{ID: "repo-1", ProjectID: "proj-1", Name: "proj-proj"}, "", res.Raw)
	if spec.Env["QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION"] != res.Raw {
		t.Fatalf("agent config env missing or altered")
	}
	if spec.Env["QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH"] != lifecycle.AgentConfigurationPath {
		t.Fatalf("agent config path = %q, want %q", spec.Env["QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH"], lifecycle.AgentConfigurationPath)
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
	tok, err := tc.CommissionStandingAgent(context.Background(), "qits", "proj-1", "developer", []string{"refs/heads/ticket/qits-1"})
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
	if claims["project"] != "proj-1" {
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

func TestCreateStandingSlotAndReapIgnoresProjectAgentTokens(t *testing.T) {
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
	old := time.Now().Add(-time.Hour)
	e.Tokens.Held = append(e.Tokens.Held, lifecycle.TokenView{TokenID: "tok-pa-1", ContextKind: "project-agent", ContextID: "qits-dev", CreatedAt: &old})
	if reaped := e.Service.ReapTokens(context.Background()); reaped != 0 {
		t.Fatalf("ReapTokens reaped %d project-agent token(s), want 0", reaped)
	}
}
