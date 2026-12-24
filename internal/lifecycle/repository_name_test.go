package lifecycle_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A repository is asked for by its UUID or by its project and name, and no name reaches another path.
func TestARepositoryIsFoundByItsNameToo(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.EscapedPath())
		if r.URL.Path == "/githost/api/projects/qits/repositories/gone" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"repository":{"id":"r1","name":"a b","projectId":"p1","projectSlug":"qits","mainBranch":"main"}}`))
	}))
	defer srv.Close()
	c := &lifecycle.RepositoryClient{URL: srv.URL}
	for key, path := range map[string]string{
		"r1":        "/githost/api/repository-records/r1",
		"qits/a":    "/githost/api/projects/qits/repositories/a",
		"qits/a b":  "/githost/api/projects/qits/repositories/a%20b",
		"qits/a?b#": "/githost/api/projects/qits/repositories/a%3Fb%23",
	} {
		asked = nil
		r, found, err := c.Find(t.Context(), key)
		if err != nil || !found || len(asked) != 1 || asked[0] != path {
			t.Errorf("%q asks %v: %v, %v", key, asked, found, err)
		}
		if want := (store.Repository{RepositoryID: "r1", RepositoryProject: "qits", RepositoryName: "a b"}); r.Ref() != want {
			t.Errorf("%q is %+v", key, r.Ref())
		}
	}
	if _, found, err := c.Find(t.Context(), "qits/gone"); found || err != nil {
		t.Errorf("an unknown name: %v, %v", found, err)
	}
	asked = nil
	for _, key := range []string{"", " ", "/a", "qits/", "qits/..", "qits/.", "../a", "qits/a/b"} {
		if _, found, err := c.Find(t.Context(), key); found || err != nil || len(asked) != 0 {
			t.Errorf("%q: %v, %v, asked %v", key, found, err, asked)
		}
	}
}

// A repository's project is the one with the slug the githost names, whatever UUID stands beside it
// (qits-4950). One nobody knows has no UUID; one that cannot be looked up is an error, not an unknown one.
func TestARepositorysProjectIsReadByItsSlug(t *testing.T) {
	slug := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"repository":{"id":"r1","name":"a","projectId":"other","projectSlug":` + slug + `,"mainBranch":"main"}}`))
	}))
	defer srv.Close()
	c := &lifecycle.RepositoryClient{URL: srv.URL, ProjectID: func(_ context.Context, slug string) (string, bool, error) {
		switch slug {
		case "qits":
			return "p1", true, nil
		case "gone":
			return "", false, nil
		}
		return "", false, errors.New("no answer for " + slug)
	}}
	for s, want := range map[string]string{`"qits"`: "p1", `"gone"`: "", `null`: ""} {
		slug = s
		if r, found, err := c.FindWithProject(t.Context(), "r1"); err != nil || !found || r.ProjectID != want {
			t.Errorf("%s: %+v %v %v", s, r, found, err)
		}
	}
	slug = `"away"`
	if r, found, err := c.FindWithProject(t.Context(), "r1"); err == nil || found || r != (lifecycle.RepositoryWithProject{}) {
		t.Errorf("a project that cannot be looked up: %+v %v", r, found)
	}
	// The rest of the row needs no qits-projects.
	if r, found, err := c.Find(t.Context(), "r1"); err != nil || !found || r != (lifecycle.Repository{ID: "r1", Name: "a", ProjectSlug: "away", MainBranch: "main"}) {
		t.Errorf("without the project's UUID: %+v %v %v", r, found, err)
	}
}

// Only the githost's own code for a UUID proves that a repository is gone (qits-4915): qits-projects closes
// work items by it.
func TestOnlyTheGitHostsWordMakesARepositoryGone(t *testing.T) {
	const id = "00000000-0000-4000-8000-0000000000e2"
	status, body := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &lifecycle.RepositoryClient{URL: srv.URL}
	const gone = `{"error":"no-such-repository"}`
	for _, f := range []struct {
		name, key    string
		status       int
		body         string
		gone, failed bool
	}{
		{"its code", id, 404, gone, true, false},
		{"its code with a message", id, 404, `{"error":"no-such-repository","message":"No repository has the name or id"}`, true, false},
		{"a gateway's 404", id, 404, "404 page not found\n", false, false},
		{"a 404 of nothing", id, 404, "", false, false},
		{"another code", id, 404, `{"error":"no-such-project"}`, false, false},
		{"a name, which may only have changed", "qits/a", 404, gone, false, false},
		{"its code beside a 500", id, 500, gone, false, true},
		{"a refusal", id, 403, gone, false, true},
		{"an answer without a repository", id, 200, `{}`, false, true},
	} {
		status, body = f.status, f.body
		if r, found, err := c.Find(t.Context(), f.key); found || r != (lifecycle.Repository{Gone: f.gone}) || (err != nil) != f.failed {
			t.Errorf("%s: %+v, %v, %v", f.name, r, found, err)
		}
	}
	srv.Close()
	if r, found, err := c.Find(t.Context(), id); found || r.Gone || err == nil {
		t.Errorf("away: %+v, %v, %v", r, found, err)
	}
}
