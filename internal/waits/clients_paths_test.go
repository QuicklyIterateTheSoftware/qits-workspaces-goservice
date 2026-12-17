package waits

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// A ref that is not an id never reaches a peer: "." and ".." are not escaped
// by url.PathEscape and would change the path of a call made with the
// service's bearer. Every lookup answers as the peer would for an unknown id.
func TestARefThatIsNotAnIdNeverReachesAPeer(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.EscapedPath())
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(peer.Close)
	projects := &ProjectsClient{URL: peer.URL, HTTP: peer.Client()}
	resolver := &HTTPResolver{ProjectsURL: peer.URL, ReleaseURL: peer.URL, HTTP: peer.Client()}
	const project = "00000000-0000-4000-8000-00000000000e"
	for _, bad := range []string{"", ".", "..", "a/b", "../projects", "%2e%2e", "a b", "a?x=1", "a#b", "-x", "a.b"} {
		if _, found, err := projects.FindWorkItem(t.Context(), bad); found || err != nil {
			t.Errorf("FindWorkItem(%q): found %v, %v", bad, found, err)
		}
		if got := projects.WorkQualifiedID(t.Context(), bad); got != "" {
			t.Errorf("WorkQualifiedID(%q) = %q", bad, got)
		}
		if err := projects.ReportWaiting(t.Context(), bad, Waiting{}); err == nil {
			t.Errorf("ReportWaiting(%q) reported", bad)
		}
		for _, kind := range []string{KindReleaseRequest, KindWorkItem, KindComments, KindCIRun} {
			if _, err := resolver.Resolve(t.Context(), kind, bad, project); !errors.Is(err, ErrNotFound) {
				t.Errorf("Resolve(%s, %q): %v, want not found", kind, bad, err)
			}
		}
		if _, err := resolver.Resolve(t.Context(), KindReleaseRequest, "qits-rr-1", bad); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("a release request under project %q: %v", bad, err)
		}
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(asked) }
	if n := count(); n != 0 {
		t.Fatalf("a bad ref reached the peer %d times", n)
	}
	// An id of the grammar is asked for.
	for _, good := range []string{"qits-123", "qits-ci-service-rr-7", project} {
		_, _, _ = projects.FindWorkItem(t.Context(), good)
	}
	if n := count(); n != 3 {
		t.Fatalf("%d of 3 ids of the grammar were asked for", n)
	}
}
