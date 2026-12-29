package agents_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
)

func TestTheIssuesOfADesk(t *testing.T) {
	status, answer, asked := 201, `{"qualifiedId":"billing-9"}`, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		asked = r.Method + " " + r.URL.String() + " " + string(body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	ctx, c := context.Background(), &agents.ProjectsClient{URL: srv.URL}
	id, err := c.OpenIssue(ctx, "billing", "It waits", "Why")
	if err != nil || id != "billing-9" || asked != `POST /projects/api/work {"archetype":"ISSUE","description":"Why","project":"billing","title":"It waits"}` {
		t.Fatalf("%q %v %s", id, err, asked)
	}
	answer = `{}`
	if _, err := c.OpenIssue(ctx, "billing", "It waits", "Why"); err == nil {
		t.Fatal("an issue without an id")
	}
	status, answer = 200, `{"entities":[{"title":"Other","qualifiedId":"billing-8"},{"title":"It waits","qualifiedId":"billing-9"}]}`
	for title, want := range map[string]string{"It waits": "billing-9", "None": ""} {
		if id, err := c.FindOpenIssue(ctx, title); err != nil || id != want {
			t.Fatalf("%s: %q %v", title, id, err)
		}
	}
	for code, ok := range map[int]bool{200: true, 404: true, 409: true, 403: false, 500: false} {
		status, answer = code, `{}`
		if err := c.ResolveIssue(ctx, "billing-9", "Over"); (err == nil) != ok {
			t.Fatalf("%d: %v", code, err)
		}
	}
	if !strings.HasPrefix(asked, "POST /projects/api/work/billing-9/status ") || !strings.Contains(asked, `"target":"RESOLVED"`) {
		t.Fatal(asked)
	}
}
