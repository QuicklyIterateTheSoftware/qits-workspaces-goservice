package agents_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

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
		if got, err := c.ListAssignedWork(ctx, "qits", "developer"); err == nil {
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
	status = 404
	if _, found, err := c.WorkItem(ctx, "qits-1"); err != nil || found {
		t.Error("a 404 is a 404", found, err)
	}
	status, calls = 409, 0
	if _, err := c.Block(ctx, "w", "why"); err == nil || calls != 2 {
		t.Error("a refused block is said as a comment", calls, err)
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
	const whole = `{"project":{"id":"p-1","slug":"qits","standingAgents":[]}}`
	for _, body = range []string{"", "  ", "null", `{}`, `{"entries":null}`, `{"entries":[` + whole + `,null]}`,
		`{"entries":[` + whole + `,{}]}`, `{"entries":[` + whole + `,{"project":null}]}`,
		`{"entries":[` + whole + `,{"project":{"slug":"other","standingAgents":[]}}]}`} {
		if got, err := c.ListProjects(ctx); err == nil {
			t.Errorf("projects %q: %v", body, got)
		}
		if got, err := c.ProjectSlugs(ctx); err == nil {
			t.Errorf("slugs %q: %v", body, got)
		}
	}
	// Only the reconcile reads the declarations; the slugs are read without them.
	for _, body = range []string{`{"entries":[{"project":{"id":"p-1","slug":"qits"}}]}`,
		`{"entries":[{"project":{"id":"p-1","slug":"qits","standingAgents":null}}]}`,
		`{"entries":[{"project":{"id":"p-1","slug":"qits","standingAgents":[{"surface":"project.agent"}]}}]}`} {
		if got, err := c.ListProjects(ctx); err == nil {
			t.Errorf("projects %q: %v", body, got)
		}
		if got, err := c.ProjectSlugs(ctx); err != nil || got["p-1"] != "qits" {
			t.Errorf("slugs %q: %v %v", body, got, err)
		}
	}
	body = `{"entries":[{"project":{"id":"p-1","standingAgents":[{"name":"developer"}]}}]}`
	if got, err := c.ListProjects(ctx); err == nil {
		t.Errorf("projects %q: %v", body, got)
	}
	for _, body = range []string{"", "null", `{}`, `{"entities":null}`, `{"entities":[{"id":"w-1"},null]}`,
		`{"entities":[{"id":"w-1"},{"qualifiedId":"qits-2"}]}`} {
		if got, err := c.ListAssignedWork(ctx, "qits", "developer"); err == nil {
			t.Errorf("work %q: %v", body, got)
		}
	}
	body = `{"entries":[],"entities":[]}`
	if got, err := c.ListProjects(ctx); err != nil || len(got) != 0 {
		t.Errorf("no projects: %v %v", got, err)
	}
	if got, err := c.ListAssignedWork(ctx, "qits", "developer"); err != nil || len(got) != 0 {
		t.Errorf("no work: %v %v", got, err)
	}
	body = `{"entries":[` + whole + `]}`
	if got, err := c.ListProjects(ctx); err != nil || len(got) != 1 {
		t.Errorf("a project without agents: %v %v", got, err)
	}
}
