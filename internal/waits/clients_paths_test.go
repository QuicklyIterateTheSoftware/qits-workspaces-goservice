package waits

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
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
		for _, kind := range []string{apigen.WaitSubjectKindReleaseRequest.String(), apigen.WaitSubjectKindWorkItem.String(), apigen.WaitSubjectKindComments.String(), apigen.WaitSubjectKindCiRun.String()} {
			if _, err := resolver.Resolve(t.Context(), kind, bad); !errors.Is(err, ErrNotFound) {
				t.Errorf("Resolve(%s, %q): %v, want not found", kind, bad, err)
			}
		}
	}
	// What qits-release would take for a request, and no event names one by (qits-5074).
	for _, part := range []string{"open", "01a2a4f3", "ci-rr", "rr-7"} {
		if _, err := resolver.Resolve(t.Context(), apigen.WaitSubjectKindReleaseRequest.String(), part); !errors.Is(err, ErrNotFound) {
			t.Errorf("Resolve(%q): %v, want not found", part, err)
		}
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(asked) }
	if n := count(); n != 0 {
		t.Fatalf("a bad ref reached the peer %d times", n)
	}
	// An id of the grammar is asked for.
	for _, good := range []string{"qits-123", "qits-ci-service-rr-7", "00000000-0000-4000-8000-00000000000e"} {
		_, _, _ = projects.FindWorkItem(t.Context(), good)
	}
	if n := count(); n != 3 {
		t.Fatalf("%d of 3 ids of the grammar were asked for", n)
	}
}
