package agents_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
)

// An answer of qits-projects that breaks off is an error, also when nothing of it arrived: read
// as "no projects" it would retire every standing agent (qits-4372).
func TestABrokenAnswerOfQitsProjectsIsAnError(t *testing.T) {
	status, body := 200, ""
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &agents.ProjectsClient{URL: srv.URL}
	ctx := context.Background()
	for _, body = range []string{"", `{"entries":[`} {
		if got, err := c.ListProjects(ctx); err == nil {
			t.Errorf("projects %q: %v", body, got)
		}
		if got, err := c.ListAssignedWork(ctx, "qits", uuid.New(), "developer"); err == nil {
			t.Errorf("work %q: %v", body, got)
		}
		if _, found, err := c.WorkItem(ctx, "qits-1"); err == nil {
			t.Errorf("item %q: found %v", body, found)
		}
	}
	// A report's answer is not used: its status says it arrived, and it is not sent again.
	if err := c.ReportWaiting(ctx, "w", agents.Waiting{}); err != nil {
		t.Error(err)
	}
	status, calls = 409, 0
	if _, err := c.Block(ctx, "w", "why"); err == nil || calls != 2 {
		t.Error("a refused block is said as a comment", calls, err)
	}
}

// Only a 404 that names the item as missing, by its code or, from a qits-projects that sends none, by
// its exact sentence, is an item that is not there. Any other 404 (a wrong path, a proxy) is an error,
// for the item and for the waiting report (qits-4385).
func TestOnlyA404ThatNamesTheWorkItemIsNoSuchItem(t *testing.T) {
	status, body := 404, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &agents.ProjectsClient{URL: srv.URL}
	for _, body = range []string{`{"message":"reworded","code":"NO_SUCH_ENTITY"}`, `{"code":"NO_SUCH_ENTITY"}`,
		`{"message":"Entity not found: qits-1"}`} {
		if _, found, err := c.WorkItem(t.Context(), "qits-1"); found || err != nil {
			t.Errorf("item %q: found %v, %v", body, found, err)
		}
		if err := c.ReportWaiting(t.Context(), "qits-1", agents.Waiting{}); err != nil {
			t.Errorf("report %q: %v", body, err)
		}
	}
	for _, body = range []string{"", "404 page not found\n", `{"message":"Not Found"}`, `{"message":"Entity not found: qits-10"}`,
		`{"message":"Entity not found: qits-1","code":"OTHER"}`} {
		if _, found, err := c.WorkItem(t.Context(), "qits-1"); found || err == nil {
			t.Errorf("item %q: found %v, no error", body, found)
		}
		if err := c.ReportWaiting(t.Context(), "qits-1", agents.Waiting{}); err == nil {
			t.Errorf("report %q: no error", body)
		}
	}
	status, body = 405, ""
	if err := c.ReportWaiting(t.Context(), "qits-1", agents.Waiting{}); err != nil {
		t.Error("a qits-projects without the report is tolerated", err)
	}
}

// A list that is not whole is an error, never a shorter list: what it leaves out would be retired
// or released (qits-4380). A real empty list is an empty list.
func TestAListOfQitsProjectsThatIsNotWholeIsAnError(t *testing.T) {
	body := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &agents.ProjectsClient{URL: srv.URL}
	ctx := context.Background()
	const whole = `{"project":{"slug":"qits","standingAgents":[]}}`
	for _, body = range []string{"", "  ", "null", `{}`, `{"entries":null}`, `{"entries":[` + whole + `,null]}`,
		`{"entries":[` + whole + `,{}]}`, `{"entries":[` + whole + `,{"project":null}]}`,
		`{"entries":[` + whole + `,{"project":{"id":"p-2","standingAgents":[]}}]}`} {
		if got, err := c.ListProjects(ctx); err == nil {
			t.Errorf("projects %q: %v", body, got)
		}
		if id, _, err := c.ProjectID(ctx, "qits"); err == nil {
			t.Errorf("the id of qits %q: %v", body, id)
		}
	}
	// Only the reconcile reads the declarations; a project's id is read without them.
	for _, body = range []string{`{"entries":[{"project":{"id":"p-1","slug":"qits"}}]}`,
		`{"entries":[{"project":{"id":"p-1","slug":"qits","standingAgents":null}}]}`,
		`{"entries":[{"project":{"id":"p-1","slug":"qits","standingAgents":[{"surface":"project.agent"}]}}]}`} {
		if got, err := c.ListProjects(ctx); err == nil {
			t.Errorf("projects %q: %v", body, got)
		}
		if id, found, err := (&agents.ProjectsClient{URL: srv.URL}).ProjectID(ctx, "qits"); err != nil || !found || id != "p-1" {
			t.Errorf("the id of qits %q: %v %v %v", body, id, found, err)
		}
	}
	for _, body = range []string{"", "null", `{}`, `{"entities":null}`, `{"entities":[{"id":"w-1"},null]}`,
		`{"entities":[{"id":"w-1"},{"title":"x"}]}`, `{"entities":[{"id":"w-1"},{"qualifiedId":" "}]}`} {
		if got, err := c.ListAssignedWork(ctx, "qits", uuid.New(), "developer"); err == nil {
			t.Errorf("work %q: %v", body, got)
		}
	}
	body = `{"entries":[],"entities":[]}`
	if got, err := c.ListProjects(ctx); err != nil || len(got) != 0 {
		t.Errorf("no projects: %v %v", got, err)
	}
	if got, err := c.ListAssignedWork(ctx, "qits", uuid.New(), "developer"); err != nil || len(got) != 0 {
		t.Errorf("no work: %v %v", got, err)
	}
	body = `{"entries":[` + whole + `]}`
	if got, err := c.ListProjects(ctx); err != nil || len(got) != 1 {
		t.Errorf("a project without agents: %v %v", got, err)
	}
}

// A caller's text reaches the path of a call only as an id; "." and ".." are not escaped.
func TestTextThatIsNoIDIsNotAskedFor(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.String())
		_, _ = w.Write([]byte(`{"id":"x","projectId":"8273c743-e0bb-4d93-90d4-391aa10d9151"}`))
	}))
	defer srv.Close()
	c := &agents.ProjectsClient{URL: srv.URL}
	for _, ref := range []string{"", ".", "..", "../projects", "a/b", "a%2fb", "a b", "a?b", "-a", "qits-1\n", strings.Repeat("a", 201)} {
		if _, found, err := c.WorkItem(t.Context(), ref); found || err != nil {
			t.Errorf("item %q: %v %v", ref, found, err)
		}
		if err := c.ReportWaiting(t.Context(), ref, agents.Waiting{}); err != nil {
			t.Errorf("report %q: %v", ref, err)
		}
		if _, err := c.Block(t.Context(), ref, "why"); err == nil {
			t.Errorf("block %q was taken", ref)
		}
		if err := c.ReassignWork(t.Context(), ref, uuid.New(), "fox", true, uuid.New()); err == nil {
			t.Errorf("reassign %q was taken", ref)
		}
	}
	if len(asked) != 0 {
		t.Error("asked", asked)
	}
	if _, found, err := c.WorkItem(t.Context(), "qits-1"); !found || err != nil || len(asked) != 1 {
		t.Error("a qualified id", found, err, asked)
	}
}

func TestReassignWork(t *testing.T) {
	fromID, toID := uuid.New(), uuid.New()
	var gotMethod, gotPath, gotContentType string
	var gotBody map[string]any
	status := http.StatusOK
	respBody := `{"qualifiedId":"qits-42"}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotContentType = r.Method, r.URL.Path, r.Header.Get("Content-Type")
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	c := &agents.ProjectsClient{URL: srv.URL}
	ctx := t.Context()

	// By assigneeId: sends assigneeType, assigneeId, expectedAssigneeId.
	if err := c.ReassignWork(ctx, "qits-42", fromID, "fox", true, toID); err != nil {
		t.Fatalf("by id: %v", err)
	}
	if gotMethod != http.MethodPatch || gotPath != "/projects/api/work/qits-42" || gotContentType != "application/json" {
		t.Fatalf("req = %s %s (%s)", gotMethod, gotPath, gotContentType)
	}
	if gotBody["assigneeType"] != "AGENT" || gotBody["assigneeId"] != toID.String() || gotBody["expectedAssigneeId"] != fromID.String() || gotBody["expectedAssignee"] != nil {
		t.Fatalf("by id body = %+v", gotBody)
	}

	// Legacy name-only assignment: sends expectedAssignee "agent:<name>".
	if err := c.ReassignWork(ctx, "qits-42", fromID, "fox", false, toID); err != nil {
		t.Fatalf("by name: %v", err)
	}
	if gotBody["expectedAssignee"] != "agent:fox" || gotBody["expectedAssigneeId"] != nil {
		t.Fatalf("by name body = %+v", gotBody)
	}

	// 409 ASSIGNEE_CHANGED (already moved concurrently) is treated as a no-op.
	status = http.StatusConflict
	respBody = `{"message":"assigned to somebody else","error":"ASSIGNEE_CHANGED"}`
	if err := c.ReassignWork(ctx, "qits-42", fromID, "fox", true, toID); err != nil {
		t.Fatalf("409 should succeed as no-op, got: %v", err)
	}

	// 404 NO_SUCH_ENTITY is treated as a no-op.
	status = http.StatusNotFound
	respBody = `{"code":"NO_SUCH_ENTITY","message":"Work item not found: qits-42"}`
	if err := c.ReassignWork(ctx, "qits-42", fromID, "fox", true, toID); err != nil {
		t.Fatalf("404 NO_SUCH_ENTITY should succeed as no-op, got: %v", err)
	}

	// 503 transient error is returned so finishTransition retries.
	status = http.StatusServiceUnavailable
	respBody = `{"message":"try again"}`
	if err := c.ReassignWork(ctx, "qits-42", fromID, "fox", true, toID); err == nil {
		t.Fatal("503 should return error")
	}
}

func TestWorkItemDecodesUnmetNeedsAndMultiSourceBlocks(t *testing.T) {
	body := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c := &agents.ProjectsClient{URL: srv.URL}
	ctx := t.Context()

	for _, tc := range []struct {
		name       string
		payload    string
		wantSource string
	}{
		{
			name:       "UNMET_NEEDS only",
			payload:    `{"id":"w-1","qualifiedId":"qits-1","projectId":"p-1","projectSlug":"qits","status":"IMPLEMENTING","archetype":"TICKET","blocked":true,"blockSource":"UNMET_NEEDS","blockSources":["UNMET_NEEDS"],"blockReason":"Waiting on unmet needs: qits-9 at REPORTED"}`,
			wantSource: "UNMET_NEEDS",
		},
		{
			name:       "EXPLICIT combined with UNMET_NEEDS",
			payload:    `{"id":"w-2","qualifiedId":"qits-2","projectId":"p-1","projectSlug":"qits","status":"IMPLEMENTING","archetype":"TICKET","blocked":true,"blockSource":"EXPLICIT","blockSources":["EXPLICIT","UNMET_NEEDS"],"blockReason":"waiting on review"}`,
			wantSource: "EXPLICIT",
		},
		{
			name:       "AGENT_WAITING",
			payload:    `{"id":"w-3","qualifiedId":"qits-3","projectId":"p-1","projectSlug":"qits","status":"IMPLEMENTING","archetype":"TICKET","blocked":true,"blockSource":"AGENT_WAITING","blockSources":["AGENT_WAITING"]}`,
			wantSource: "AGENT_WAITING",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body = tc.payload
			w, found, err := c.WorkItem(ctx, "qits-1")
			if err != nil || !found {
				t.Fatalf("WorkItem: found=%v err=%v", found, err)
			}
			if w.Blocked == nil || !*w.Blocked {
				t.Fatalf("Blocked = %v, want true", w.Blocked)
			}
			if w.BlockSource == nil || *w.BlockSource != tc.wantSource {
				t.Fatalf("BlockSource = %v, want %q", w.BlockSource, tc.wantSource)
			}
		})
	}
}
