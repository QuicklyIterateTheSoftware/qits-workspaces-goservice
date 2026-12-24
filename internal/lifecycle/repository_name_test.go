package lifecycle_test

import (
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
