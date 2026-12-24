package agents_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

type items func(ref string) (agents.WorkItem, bool, error)

func (f items) WorkItem(_ context.Context, ref string) (agents.WorkItem, bool, error) { return f(ref) }

// A qualified id is looked up once: it never stands for another item. A failure is not kept.
func TestWorkIDsKeepsWhatAQualifiedIDStandsFor(t *testing.T) {
	asked, down := 0, true
	ids := agents.WorkIDs{Items: items(func(ref string) (agents.WorkItem, bool, error) {
		asked++
		if down {
			return agents.WorkItem{}, false, errors.New("connection refused")
		}
		return agents.WorkItem{ID: strings.ToUpper(idsItem)}, ref == "qits-1", nil
	})}
	find := func(ref, want string, found, fails bool, lookups int) {
		t.Helper()
		if id, ok, err := ids.Find(t.Context(), ref); id != want || ok != found || (err != nil) != fails || asked != lookups {
			t.Errorf("%q: %q %v %v after %d lookups", ref, id, ok, err, asked)
		}
	}
	find(strings.ToUpper(idsItem), idsItem, true, false, 0)
	find("  ", "", false, false, 0)
	find("qits-1", "", false, true, 1)
	down = false
	find(" qits-1 ", idsItem, true, false, 2)
	find("qits-1", idsItem, true, false, 2)
	find("qits-2", "", false, false, 3)
	find("qits-2", "", false, false, 4)
	if _, _, err := (&agents.WorkIDs{}).Find(t.Context(), "qits-1"); err == nil {
		t.Error("an id nobody can look up is no error")
	}
}
