package agents_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
)

const (
	idsProject = "8273c743-e0bb-4d93-90d4-391aa10d9151"
	idsItem    = "01a250f3-0000-7000-8000-0000000000aa"
)

// An item of qits-projects has the UUIDs of itself and of its project, whichever of the project's two
// ids the answer gives (qits-4935). What it cannot tell is an error, never "no such item".
func TestAWorkItemHasItsProjectsUUIDFromEitherID(t *testing.T) {
	item, projects := "", `{"entries":[{"project":{"id":"`+idsProject+`","slug":"qits"}}]}`
	lists := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/projects/api/projects" {
			lists++
			_, _ = w.Write([]byte(projects))
			return
		}
		_, _ = w.Write([]byte(item))
	}))
	defer srv.Close()
	c := &agents.ProjectsClient{URL: srv.URL}
	item = `{"id":"` + idsItem + `","qualifiedId":"qits-1","projectId":"` + idsProject + `","projectSlug":"qits"}`
	if w, ok, err := c.WorkItem(t.Context(), "qits-1"); err != nil || !ok || w.ProjectID != idsProject || lists != 0 {
		t.Errorf("both ids: %+v %v %v, %d lists", w, ok, err, lists)
	}
	for _, project := range []string{`"projectSlug":"qits"`, `"projectId":"qits","projectSlug":"qits"`, `"projectId":"qits"`} {
		item = `{"id":"` + idsItem + `","qualifiedId":"qits-1",` + project + `}`
		if w, ok, err := c.WorkItem(t.Context(), "qits-1"); err != nil || !ok || w.ProjectID != idsProject || lists != 1 {
			t.Errorf("%s: %+v %v %v, %d lists", project, w, ok, err, lists)
		}
	}
	for _, item = range []string{`{"qualifiedId":"qits-1","projectSlug":"qits"}`, `{"id":"qits-1","qualifiedId":"qits-1","projectSlug":"qits"}`,
		`{"id":"` + idsItem + `","qualifiedId":"qits-1"}`, `{"id":"` + idsItem + `","qualifiedId":"x-1","projectSlug":"nowhere"}`} {
		if w, ok, err := c.WorkItem(t.Context(), "qits-1"); err == nil || ok {
			t.Errorf("%s: %+v %v, no error", item, w, ok)
		}
	}
}
