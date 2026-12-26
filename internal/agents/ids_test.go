package agents_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
)

const (
	idsProject = "8273c743-e0bb-4d93-90d4-391aa10d9151"
	idsItem    = "01a250f3-0000-7000-8000-0000000000aa"
)

// An item of qits-projects has its UUID and its project by either id, for which nobody else is asked
// (qits-4935, qits-4964). What it cannot tell is an error, never "no such item".
func TestAWorkItemHasItsProjectByEitherID(t *testing.T) {
	item, others := "", 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects/api/work/qits-1" {
			others++
		}
		_, _ = w.Write([]byte(item))
	}))
	defer srv.Close()
	c := &agents.ProjectsClient{URL: srv.URL}
	item = `{"id":"` + idsItem + `","qualifiedId":"qits-1","projectId":"` + idsProject + `","projectSlug":"qits"}`
	if w, ok, err := c.WorkItem(t.Context(), "qits-1"); err != nil || !ok || w.ProjectID != idsProject || w.ProjectSlug != "qits" {
		t.Errorf("both ids: %+v %v %v", w, ok, err)
	}
	for _, project := range []string{`"projectSlug":"qits"`, `"projectId":"qits","projectSlug":"qits"`, `"projectId":"qits"`} {
		item = `{"id":"` + idsItem + `","qualifiedId":"qits-1",` + project + `}`
		if w, ok, err := c.WorkItem(t.Context(), "qits-1"); err != nil || !ok || w.ProjectID != "" || w.ProjectSlug != "qits" {
			t.Errorf("%s: %+v %v %v", project, w, ok, err)
		}
	}
	// The item is known by its qualified id alone, which is no UUID in the field of one.
	for _, item = range []string{`{"qualifiedId":"qits-1","projectSlug":"qits"}`, `{"id":"qits-1","qualifiedId":"qits-1","projectSlug":"qits"}`} {
		if w, ok, err := c.WorkItem(t.Context(), "qits-1"); err != nil || !ok || w.ID != "" || w.QualifiedID != "qits-1" || w.ProjectSlug != "qits" {
			t.Errorf("%s: %+v %v %v", item, w, ok, err)
		}
	}
	for _, item = range []string{`{"projectSlug":"qits"}`, `{"id":" ","qualifiedId":"","projectSlug":"qits"}`, `{"qualifiedId":"qits","projectSlug":"qits"}`,
		`{"id":"` + idsItem + `","qualifiedId":"qits-1"}`} {
		if w, ok, err := c.WorkItem(t.Context(), "qits-1"); err == nil || ok {
			t.Errorf("%s: %+v %v, no error", item, w, ok)
		}
	}
	if others != 0 {
		t.Errorf("%d other questions", others)
	}
}

// A project's slug is asked by its UUID, once: it never changes. Only a 404 that names the project says
// that there is none, for a minute; whatever else goes wrong is an error, and the next call asks again.
func TestAProjectsSlugByItsUUID(t *testing.T) {
	status, body := 200, `{"project":{"id":"another","slug":"qits"}}`
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	now := time.Now()
	c := &agents.ProjectsClient{URL: srv.URL, Now: func() time.Time { return now }}
	want := func(id, slug string, fails bool, asks int) {
		t.Helper()
		asked = nil
		if got, err := c.ProjectSlug(t.Context(), id); got != slug || (err != nil) != fails || len(asked) != asks {
			t.Errorf("%s, answered %d %s: %q %v, asked %v", id, status, body, got, err, asked)
		}
	}
	const gone = "00000000-0000-4000-8000-0000000000ff"
	want("qits", "", false, 0)
	want("", "", false, 0)
	want(strings.ToUpper(idsProject), "qits", false, 1)
	status, body = 503, ""
	now = now.Add(24 * time.Hour)
	want(idsProject, "qits", false, 0)

	want(gone, "", true, 1)
	for _, body = range []string{"", "404 page not found\n", `{"message":"Not Found"}`, `{"message":"Project not found: ` + idsProject + `"}`} {
		status = 404
		want(gone, "", true, 1)
	}
	for _, body = range []string{"", "null", `{}`, `{"project":null}`, `{"project":{"id":"` + gone + `"}}`, `{"project":{"slug":" "}}`} {
		status = 200
		want(gone, "", true, 1)
	}
	status, body = 404, `{"message":"Project not found: `+gone+`"}`
	want(gone, "", false, 1)
	status, body = 200, `{"project":{"slug":"late"}}`
	want(gone, "", false, 0)
	now = now.Add(time.Minute)
	want(gone, "late", false, 1)
}

// What a new workspace is filled with: every project's wrapper by its id, and no project without one.
func TestFillProjects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/api/projects":
			_, _ = w.Write([]byte(`{"entries":[{"project":{"id":"p-1","slug":"qits"}},{"project":{"id":"p-2","slug":"new"}}]}`))
		case "/githost/api/projects/qits/repositories":
			_, _ = w.Write([]byte(`{"entries":[{"repository":{"id":"r-1","name":"qits-ci-service"}},{"repository":{"id":"r-2","name":"qits-qits"}}]}`))
		default:
			_, _ = w.Write([]byte(`{"entries":[]}`))
		}
	}))
	defer srv.Close()
	got, err := (&agents.ProjectsClient{URL: srv.URL, GithostURL: srv.URL}).FillProjects(t.Context())
	if err != nil || len(got) != 1 || got[0] != (workspacefill.Project{ID: "p-1", Slug: "qits", Wrapper: "qits-qits"}) {
		t.Fatalf("%+v %v", got, err)
	}
}
