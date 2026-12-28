package server_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

// A container's token is of the kind workspace and names no agent. Without the claim project it changes
// nothing here, as with it (qits-5404).
func TestAContainersTokenChangesNothing(t *testing.T) {
	f := startIDs(t)
	token := func(project any) string {
		return f.idp.MintWith(t, map[string]any{"sub": "tok-workspace-7", "context_kind": "workspace", "context_id": "7",
			"workspace": "billing/invoices/ws-7", "project": project}, api.Agent)
	}
	named, bare := token(lt.ProjectID), token(nil)
	paths := strings.NewReplacer("{agentId}", f.mine.ID.String(), "{projectId}", lt.ProjectID, "{leaseId}", uuid.NewString(),
		"{waitId}", uuid.NewString(), "{attachmentId}", uuid.NewString())
	asked := 0
	for _, r := range api.Routes {
		if r.Method == http.MethodGet {
			continue
		}
		id := "7"
		if strings.Contains(r.Path, "/agents/{id}") {
			id = f.mine.ID.String()
		}
		path := strings.ReplaceAll(paths.Replace(r.Path), "{id}", id)
		body := `{"label":"mine","timeout":"PT1H","work":"qits-1","text":"x","claimant":"c","host":"h","state":"RUNNING","sessionId":"s","limits":[]}`
		was, _ := f.do(named, r.Method, path, body)
		got, answer := f.do(bare, r.Method, path, body)
		refused := got == 403
		switch {
		case strings.HasPrefix(r.Path, ws+"/waits"): // finds no holder in the token
			refused = got == 400
		case strings.HasPrefix(r.Path, ws+"/adhoc/leases/{leaseId}/"): // there is none; it takes its holder alone
			refused = got == 404
		case r.Path == ws+"/agents/me/quota": // no agent has this token
			refused = got == 404
		case !slices.Contains(r.Roles, api.Agent): // the route refuses it; not each one is served here
			refused = got == 403 || got == 404
		}
		if got != was || !refused {
			t.Errorf("%s: %d %s; %d with the claim", r.Key(), got, answer, was)
		}
		asked++
	}
	if asked < 40 {
		t.Errorf("only %d writes were asked for", asked)
	}
	for _, bearer := range []string{named, bare} {
		if code, body := f.do(bearer, http.MethodPost, "/workspaces/agent/"+f.mine.ID.String()+"/files", "{}"); code != 403 {
			t.Errorf("the proxy: %d %s", code, body)
		}
	}
}
