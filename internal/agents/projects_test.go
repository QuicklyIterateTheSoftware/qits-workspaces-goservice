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
