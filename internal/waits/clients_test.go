package waits

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

// The HTTP clients against httptest peers: Java HttpAgentWaitingReporterTest,
// HttpWaitSubjectResolverTest and ProjectSlugsTest, plus the events log's
// paging and the work item lookup.

type call struct{ method, path, query, bearer, body string }

type peer struct {
	*httptest.Server
	mu    sync.Mutex
	calls []call
}

func (p *peer) all() []call { p.mu.Lock(); defer p.mu.Unlock(); return append([]call(nil), p.calls...) }

// servePeer records every call and answers with handle (status, body).
func servePeer(t *testing.T, handle func(r *http.Request) (int, string)) *peer {
	p := &peer{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.calls = append(p.calls, call{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), string(body)})
		p.mu.Unlock()
		status, answer := handle(r)
		if answer != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(p.Close)
	return p
}

// bearerClient sends the service's bearer, as httpx.NewClient does.
type bearerClient struct{ next http.RoundTripper }

func (b bearerClient) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer machine")
	return b.next.RoundTrip(r)
}

func machine() *http.Client { return &http.Client{Transport: bearerClient{http.DefaultTransport}} }

// --- HttpAgentWaitingReporterTest ---

func TestTheReportIsPostedToTheWorkItemsAPIWithTheServiceBearer(t *testing.T) {
	p := servePeer(t, func(*http.Request) (int, string) { return 204, "" })
	c := &ProjectsClient{URL: p.URL, HTTP: machine()}
	if err := c.ReportWaiting(t.Context(), "8d1c-work", Waiting{Waiting: true, Cause: "Stop", SessionID: ptr("s-1"), At: 1234}); err != nil {
		t.Fatal(err)
	}
	got := p.all()
	pEq(t, []string{got[0].method + " " + got[0].path, got[0].bearer}, []string{"POST /projects/api/work/8d1c-work/agent-waiting", "Bearer machine"})
	var body map[string]any
	_ = json.Unmarshal([]byte(got[0].body), &body)
	pEq(t, body, map[string]any{"waiting": true, "cause": "Stop", "sessionId": "s-1", "at": float64(1234)})
}

func TestADeclaredWaitIsNamedInWaitingOn(t *testing.T) {
	p := servePeer(t, func(*http.Request) (int, string) { return 204, "" })
	c := &ProjectsClient{URL: p.URL}
	_ = c.ReportWaiting(t.Context(), "8d1c-work", Waiting{Waiting: true, Cause: "Wait", WaitingOn: ptr("release-request 42"), SessionID: ptr("s-1"), At: 1234})
	has(t, p.all()[0].body, `"cause":"Wait"`)
	has(t, p.all()[0].body, `"waitingOn":"release-request 42"`)
	// Java sends a null session as null; only waitingOn is left out.
	_ = c.ReportWaiting(t.Context(), "w", Waiting{Cause: "Stop", At: 1})
	pEq(t, p.all()[1].body, `{"waiting":false,"cause":"Stop","sessionId":null,"at":1}`)
}

func TestAQitsProjectsWithoutTheAPIIsTolerated(t *testing.T) {
	for _, status := range []int{405, 200} {
		p := servePeer(t, func(*http.Request) (int, string) { return status, "" })
		if err := (&ProjectsClient{URL: p.URL}).ReportWaiting(t.Context(), "w", Waiting{Cause: "Stop"}); err != nil {
			t.Fatal(status, err)
		}
	}
}

// A 404 that names the item is an item qits-projects does not know, and not reported again; any other
// 404 is a failure for the relay to log (qits-4385).
func TestAReportsOther404Fails(t *testing.T) {
	for body, fails := range map[string]bool{
		`{"message":"reworded","code":"NO_SUCH_ENTITY"}`: false,
		`{"message":"Entity not found: w"}`:              false,
		"":                                               true,
		"404 page not found\n":                           true,
		`{"message":"Not Found"}`:                        true,
		`{"message":"Entity not found: w","code":"OTHER"}`: true,
	} {
		p := servePeer(t, func(*http.Request) (int, string) { return 404, body })
		if err := (&ProjectsClient{URL: p.URL}).ReportWaiting(t.Context(), "w", Waiting{Cause: "Stop"}); (err != nil) != fails {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestAnyOtherRefusalFailsForTheRelayToLog(t *testing.T) {
	for _, status := range []int{500, 403, 400} {
		p := servePeer(t, func(*http.Request) (int, string) { return status, "" })
		if err := (&ProjectsClient{URL: p.URL}).ReportWaiting(t.Context(), "w", Waiting{Cause: "Stop"}); err == nil {
			t.Fatal(status)
		}
	}
	if err := (&ProjectsClient{URL: "http://127.0.0.1:1"}).ReportWaiting(t.Context(), "w", Waiting{}); err == nil {
		t.Fatal("no answer is no error")
	}
}

// --- HttpWaitSubjectResolverTest ---

var rT0 = time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)

func rAt(d time.Duration) *time.Time { t := rT0.Add(d); return &t }

// resolverOn answers every path in routes; any other path fails the test.
func resolverOn(t *testing.T, routes map[string]func(*http.Request) (int, string)) (*HTTPResolver, *peer) {
	p := servePeer(t, func(r *http.Request) (int, string) {
		h, ok := routes[r.URL.Path]
		if !ok {
			t.Errorf("not this client: %s", r.URL)
			return 500, ""
		}
		return h(r)
	})
	return &HTTPResolver{ProjectsURL: p.URL, ReleaseURL: p.URL + "/", HTTP: machine(), OverdueFactor: 2,
		OverdueGrace: 15 * time.Minute, UnpredictedAfter: 2 * time.Hour, Now: func() time.Time { return rT0.Add(time.Hour) }}, p
}

func answer(status int, body string) func(*http.Request) (int, string) {
	return func(*http.Request) (int, string) { return status, body }
}

func TestAReleaseRequestIsReadInAnyRepository(t *testing.T) {
	r, p := resolverOn(t, map[string]func(*http.Request) (int, string){
		"/release/api/repositories/-/release-requests/qits-x-rr-3": answer(200, `{"request":{"qualifiedId":"qits-x-rr-3",`+
			`"state":"REJECTED","updatedAt":"2026-10-28T09:00:00Z","detail":"Automation golden-recordings failed","other":1}}`),
	})
	got, err := r.Resolve(t.Context(), apigen.WaitSubjectKindReleaseRequest.String(), "qits-x-rr-3")
	if err != nil {
		t.Fatal(err)
	}
	pEq(t, *got, Resolved{SubjectQualifiedID: "qits-x-rr-3", State: "REJECTED", StateAt: &rT0,
		Detail: "Automation golden-recordings failed"})
	pEq(t, p.all()[0].bearer, "Bearer machine")
}

func TestAnAnswerWithoutTheSubjectIsNoAnswer(t *testing.T) {
	r, _ := resolverOn(t, map[string]func(*http.Request) (int, string){
		"/release/api/repositories/-/release-requests/qa-rr-1": answer(200, `{"request":null}`),
		"/release/api/repositories/-/release-requests/qb-rr-1": answer(204, ``),
		"/release/api/repositories/-/release-requests/qc-rr-1": answer(200, `{"request":{"id":"u-1","state":"FINALIZED"}}`),
		"/projects/api/work/c":                                 answer(200, `{"qualifiedId":"x"}`),
		"/release/api/projects/-/steps/4":                      answer(200, `{"step":null}`),
		"/release/api/branch-deliveries":                       answer(200, `null`),
	})
	for _, c := range []struct{ kind, ref, want string }{
		{apigen.WaitSubjectKindReleaseRequest.String(), "qa-rr-1", "qits-release answered no release request for qa-rr-1."},
		{apigen.WaitSubjectKindReleaseRequest.String(), "qb-rr-1", "qits-release answered no release request for qb-rr-1."},
		{apigen.WaitSubjectKindReleaseRequest.String(), "qc-rr-1", "qits-release answered no release request for qc-rr-1."},
		{apigen.WaitSubjectKindWorkItem.String(), "c", "qits-projects answered no work item for c."},
		{apigen.WaitSubjectKindCiRun.String(), "4", "qits-release answered no step run for 4."},
		{apigen.WaitSubjectKindBranch.String(), "e", "qits-release answered no deliveries for branch e."},
	} {
		_, err := r.Resolve(t.Context(), c.kind, c.ref)
		if err == nil || err.Error() != c.want || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", c.ref, err)
		}
	}
}

// Read as "no delivery", an answer without its deliveries would end the wait as unfollowed
// (qits-4380).
func TestABranchAnswerWithoutItsDeliveriesIsNoAnswer(t *testing.T) {
	for _, body := range []string{``, `{}`, `{"everywhere":"JOINED","deliveries":null}`} {
		r, _ := resolverOn(t, map[string]func(*http.Request) (int, string){"/release/api/branch-deliveries": answer(200, body)})
		_, err := r.Resolve(t.Context(), apigen.WaitSubjectKindBranch.String(), "e")
		if err == nil || err.Error() != "qits-release answered no deliveries for branch e." || errors.Is(err, ErrNotFound) {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestAWorkItemHasItsStatusAndItsCommentsHaveNone(t *testing.T) {
	r, _ := resolverOn(t, map[string]func(*http.Request) (int, string){
		"/projects/api/work/qits-1702": answer(200, `{"id":"u-7","qualifiedId":"qits-1702","status":"IMPLEMENTING",`+
			`"updatedAt":"2026-10-28T09:00:00Z","archetype":"TICKET","projectId":null}`),
	})
	got, _ := r.Resolve(t.Context(), apigen.WaitSubjectKindWorkItem.String(), "qits-1702")
	pEq(t, *got, Resolved{SubjectID: "u-7", SubjectQualifiedID: "qits-1702", State: "IMPLEMENTING", StateAt: &rT0})
	got, _ = r.Resolve(t.Context(), apigen.WaitSubjectKindComments.String(), "qits-1702")
	pEq(t, *got, Resolved{SubjectID: "u-7", SubjectQualifiedID: "qits-1702"})
}

func TestAStepRunHasItsStateSinceItsLatestInstantAndAnExpectedFinish(t *testing.T) {
	r, p := resolverOn(t, map[string]func(*http.Request) (int, string){
		"/release/api/projects/-/steps/11": answer(200, `{"step":{"id":11,"state":"RUNNING","queuedAt":"2026-10-28T09:00:00Z",`+
			`"startedAt":"2026-10-28T09:01:00Z","finishedAt":null,"expectedSeconds":180,"other":1}}`),
		"/release/api/projects/-/steps/12": answer(200, `{"step":{"id":12,"state":"SUCCEEDED","queuedAt":"2026-10-28T09:00:00Z",`+
			`"startedAt":"2026-10-28T09:01:00Z","finishedAt":"2026-10-28T09:10:00Z","expectedSeconds":null}}`),
		"/release/api/projects/-/steps/13": answer(200, `{"step":{"id":13,"state":"QUEUED","queuedAt":1793178000}}`),
	})
	r1, err := r.Resolve(t.Context(), apigen.WaitSubjectKindCiRun.String(), "11")
	if err != nil {
		t.Fatal(err)
	}
	pEq(t, []any{r1.SubjectID, r1.SubjectQualifiedID, r1.State, *r1.StateAt, *r1.ExpectedBy},
		[]any{"11", "", "RUNNING", *rAt(time.Minute), time.Date(2026, 10, 28, 9, 22, 0, 0, time.UTC)})
	pEq(t, p.all()[0].bearer, "Bearer machine")
	r2, _ := r.Resolve(t.Context(), apigen.WaitSubjectKindCiRun.String(), "12")
	pEq(t, []time.Time{*r2.StateAt, *r2.ExpectedBy}, []time.Time{*rAt(10 * time.Minute), *rAt(2 * time.Hour)})
	r3, _ := r.Resolve(t.Context(), apigen.WaitSubjectKindCiRun.String(), "13")
	// Jackson reads a number as epoch seconds.
	pEq(t, []time.Time{r3.StateAt.UTC(), r3.ExpectedBy.UTC()}, []time.Time{rT0, *rAt(2 * time.Hour)})
}

func TestAStepRunIsReadOnlyByItsNumber(t *testing.T) {
	r, p := resolverOn(t, map[string]func(*http.Request) (int, string){
		"/release/api/projects/-/steps/5": answer(404, `{"message":"No step run 5 here."}`),
	})
	for _, ref := range []string{"r-1", "00000000-0000-4000-8000-0000000000c2", "-1", "1.5"} {
		if _, err := r.Resolve(t.Context(), apigen.WaitSubjectKindCiRun.String(), ref); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want not found", ref, err)
		}
	}
	pEq(t, len(p.all()), 0)
	_, err := r.Resolve(t.Context(), apigen.WaitSubjectKindCiRun.String(), "5")
	if !errors.Is(err, ErrNotFound) || err.Error() != "qits-release knows no step run 5." {
		t.Fatal(err)
	}
}

func TestExpectedByCountsFromNowForAPredictedRunNotStartedYet(t *testing.T) {
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	secs := func(v int64) *int64 { return &v }
	queued := stepRun{State: "QUEUED", QueuedAt: javaTime{&rT0}, ExpectedSeconds: secs(30)}
	pEq(t, expectedBy(queued, now, 2, 15*time.Minute, 2*time.Hour), now.Add(time.Minute+15*time.Minute))
	pEq(t, expectedBy(queued, now, 3, 5*time.Minute, 2*time.Hour), now.Add(90*time.Second+5*time.Minute))
	queued.ExpectedSeconds = secs(1)
	pEq(t, expectedBy(queued, now, 1.5, 0, 0), now.Add(1500*time.Millisecond))
	unpredicted := stepRun{QueuedAt: javaTime{&rT0}}
	pEq(t, expectedBy(unpredicted, now, 2, 15*time.Minute, 4*time.Hour), rT0.Add(4*time.Hour))
	pEq(t, expectedBy(stepRun{}, now, 2, 0, time.Hour), now.Add(time.Hour))
}

func TestABranchIsItsDeliveriesInEveryProject(t *testing.T) {
	r, p := resolverOn(t, map[string]func(*http.Request) (int, string){
		"/release/api/branch-deliveries": func(q *http.Request) (int, string) {
			b := q.URL.Query().Get("branch")
			if strings.HasPrefix(b, "maintenance/") {
				return 200, `{"branch":"` + b + `","everywhere":null,"deliveries":[]}`
			}
			return 200, `{"branch":"` + b + `","everywhere":"JOINED","deliveries":[` +
				`{"projectSlug":"qits","repoId":"r-1","repository":"qits-ci-service","step":"FAILED","qualifiedId":"qits-ci-service-rr-4","runId":"run-9","changedAt":"2026-10-28T09:00:00Z"},` +
				`null,` +
				`{"projectSlug":null,"repository":"qits-ci-frontend","step":"JOINED","qualifiedId":"qits-ci-frontend-rr-2","runId":null,"changedAt":"2026-10-28T09:00:05Z"}]}`
		},
	})
	got, err := r.Resolve(t.Context(), apigen.WaitSubjectKindBranch.String(), "ticket/qits-1961")
	if err != nil {
		t.Fatal(err)
	}
	pEq(t, []string{got.SubjectID, got.SubjectQualifiedID, got.State}, []string{"", "", ""})
	pEq(t, *got.Branch, Branch{Everywhere: "JOINED", Deliveries: []Delivery{
		{Repository: "qits-ci-service", ProjectSlug: "qits", Step: "FAILED", QualifiedID: "qits-ci-service-rr-4", RunID: "run-9", ChangedAt: &rT0},
		{Repository: "qits-ci-frontend", Step: "JOINED", QualifiedID: "qits-ci-frontend-rr-2", ChangedAt: rAt(5 * time.Second)}}})
	unfollowed, err := r.Resolve(t.Context(), apigen.WaitSubjectKindBranch.String(), "maintenance/x")
	if err != nil || unfollowed.Branch.Everywhere != "" || len(unfollowed.Branch.Deliveries) != 0 {
		t.Fatal(unfollowed, err)
	}
	calls := p.all()
	pEq(t, []string{calls[0].query, calls[1].query}, []string{"branch=ticket%2Fqits-1961", "branch=maintenance%2Fx"})
}

func TestA404ThatNamesTheSubjectIsNoSuchSubjectAndATimeoutIsNoAnswer(t *testing.T) {
	r, _ := resolverOn(t, map[string]func(*http.Request) (int, string){
		"/release/api/repositories/-/release-requests/qits-x-rr-3": answer(503, ""),
		"/release/api/projects/-/steps/9":                          answer(404, `{"message":"No step run 9 here."}`),
		"/projects/api/work/garbled":                               answer(200, `{"id":`),
	})
	_, missing := r.Resolve(t.Context(), apigen.WaitSubjectKindCiRun.String(), "9")
	if missing == nil || missing.Error() != "qits-release knows no step run 9." || !errors.Is(missing, ErrNotFound) {
		t.Fatal(missing)
	}
	_, refused := r.Resolve(t.Context(), apigen.WaitSubjectKindReleaseRequest.String(), "qits-x-rr-3")
	if refused == nil || refused.Error() != "qits-release answered 503 for the release request qits-x-rr-3." || errors.Is(refused, ErrNotFound) {
		t.Fatal(refused)
	}
	_, garbled := r.Resolve(t.Context(), apigen.WaitSubjectKindWorkItem.String(), "garbled")
	if garbled == nil || !strings.HasPrefix(garbled.Error(), "qits-projects did not answer for the work item garbled: ") || errors.Is(garbled, ErrNotFound) {
		t.Fatal(garbled)
	}
	slow := servePeer(t, func(q *http.Request) (int, string) { <-q.Context().Done(); return 200, "" })
	timed := &HTTPResolver{ProjectsURL: slow.URL, HTTP: &http.Client{Timeout: 50 * time.Millisecond}}
	_, timeout := timed.Resolve(t.Context(), apigen.WaitSubjectKindWorkItem.String(), "qits-1702")
	if timeout == nil || !strings.HasPrefix(timeout.Error(), "qits-projects did not answer for the work item qits-1702: ") || errors.Is(timeout, ErrNotFound) {
		t.Fatal(timeout)
	}
}

// A wait ends on a 404 only when the provider names the subject as missing, in the words qits-projects
// and qits-release answer with; any other 404 is a failure, asked again (qits-4382).
func TestOnlyA404ThatNamesTheSubjectIsNotFound(t *testing.T) {
	for _, c := range []struct{ kind, ref, path, gone, code string }{
		{apigen.WaitSubjectKindWorkItem.String(), "qits-7", "/projects/api/work/qits-7", "Entity not found: qits-7", "NO_SUCH_ENTITY"},
		{apigen.WaitSubjectKindComments.String(), "qits-7", "/projects/api/work/qits-7", "Entity not found: qits-7", "NO_SUCH_ENTITY"},
		{apigen.WaitSubjectKindReleaseRequest.String(), "qx-rr-3", "/release/api/repositories/-/release-requests/qx-rr-3", "No release request qx-rr-3.", "NO_SUCH_RELEASE_REQUEST"},
		{apigen.WaitSubjectKindCiRun.String(), "9", "/release/api/projects/-/steps/9", "No step run 9 here.", "NO_SUCH_STEP_RUN"},
		// qits-release answers a branch it does not follow with no deliveries, never with a 404.
		{apigen.WaitSubjectKindBranch.String(), "ticket/qits-7", "/release/api/branch-deliveries", "", ""},
	} {
		body := ""
		r, _ := resolverOn(t, map[string]func(*http.Request) (int, string){
			c.path: func(*http.Request) (int, string) { return 404, body },
		})
		for _, body = range []string{"", "404 page not found\n", `{"message":"Not Found"}`, `{"message":"Entity not found: qits-70"}`, `{"message":7}`,
			`{"message":"` + c.gone + `","code":"NO_SUCH_PROJECT"}`, `{"message":"","code":""}`} {
			_, err := r.Resolve(t.Context(), c.kind, c.ref)
			if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), " answered 404 for the ") {
				t.Errorf("%s %q: %v", c.kind, body, err)
			}
		}
		if c.gone == "" {
			continue
		}
		// The code first; the sentence only of a provider that sends none (qits-4385).
		for _, body = range []string{`{"message":"` + c.gone + `"}`, `{"message":"` + c.gone + `","code":"` + c.code + `"}`,
			`{"message":"reworded","code":"` + c.code + `"}`} {
			if _, err := r.Resolve(t.Context(), c.kind, c.ref); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s %q: %v, want not found", c.kind, body, err)
			}
		}
	}
}

func TestAnOtherWaitResolvesNothing(t *testing.T) {
	r, p := resolverOn(t, nil)
	for _, k := range []string{apigen.WaitSubjectKindOther.String(), apigen.WaitSubjectKindTimer.String(), ""} {
		if got, err := r.Resolve(t.Context(), k, ""); got != nil || err != nil {
			t.Fatal(got, err)
		}
	}
	pEq(t, len(p.all()), 0)
}

// --- the work item lookup (Java HttpWorkItemLookup) ---

func TestAWorkItemIsFoundAndA404IsNone(t *testing.T) {
	p := servePeer(t, func(q *http.Request) (int, string) {
		switch q.URL.Path {
		case "/projects/api/work/qits-1":
			return 200, `{"id":"u-1","qualifiedId":"qits-1","archetype":"TICKET","projectId":"` + slugQits + `","status":"DONE"}`
		case "/projects/api/work/qits-2":
			return 200, `{"id":"u-2","qualifiedId":"qits-2","archetype":"TICKET","projectSlug":"qits"}`
		case "/projects/api/work/qits-3":
			return 200, `{"id":"u-3","qualifiedId":"qits-3","archetype":"TICKET","projectId":"other"}`
		case "/projects/api/work/unlisted":
			return 200, `{"id":"u-4","qualifiedId":"qits-4","archetype":"TICKET","projectSlug":"nowhere"}`
		case "/projects/api/work/homeless":
			return 200, `{"id":"u-5","qualifiedId":"qits-5","archetype":"TICKET"}`
		case "/projects/api/work/renamed":
			return 200, `{"id":"qits-6","qualifiedId":"qits-6","archetype":"TICKET","projectSlug":"qits"}`
		case "/projects/api/projects":
			return 200, `{"entries":[{"project":{"id":"` + slugQits + `","slug":"qits"}},{"project":{"id":"` + slugOther + `","slug":"other"}}]}`
		case "/projects/api/work/no-id":
			return 200, `{"qualifiedId":"x"}`
		case "/projects/api/work/broken":
			return 502, ""
		case "/projects/api/work/qits-404":
			return 404, `{"message":"Entity not found: qits-404"}`
		case "/projects/api/work/qits-405":
			return 404, `{"message":"reworded","code":"NO_SUCH_ENTITY"}`
		case "/projects/api/work/coded":
			return 404, `{"message":"Entity not found: coded","code":"OTHER"}`
		}
		return 404, ""
	})
	c := &ProjectsClient{URL: p.URL + "/"}
	item, ok, err := c.FindWorkItem(t.Context(), "qits-1")
	if err != nil || !ok {
		t.Fatal(err)
	}
	pEq(t, item, WorkItem{ID: "u-1", QualifiedID: "qits-1", Archetype: "TICKET", ProjectID: slugQits})
	for _, ref := range []string{"qits-404", "qits-405"} {
		if _, ok, err := c.FindWorkItem(t.Context(), ref); ok || err != nil {
			t.Fatal(ref, err)
		}
	}
	// A project named by its slug alone, in either field, is known by its UUID (qits-4935).
	for ref, project := range map[string]string{"qits-2": slugQits, "qits-3": slugOther} {
		if item, ok, err := c.FindWorkItem(t.Context(), ref); err != nil || !ok || item.ProjectID != project {
			t.Fatal(ref, item, ok, err)
		}
	}
	// An item that is there, but whose ids cannot be told, is an error and not "no such item".
	for _, ref := range []string{"no-id", "renamed", "homeless", "unlisted"} {
		if _, ok, err := c.FindWorkItem(t.Context(), ref); ok || err == nil {
			t.Fatal(ref, ok, err)
		}
	}
	// A 404 that does not name the item is a failure (qits-4385).
	for _, ref := range []string{"misrouted", "coded"} {
		if _, ok, err := c.FindWorkItem(t.Context(), ref); ok || err == nil || err.Error() != "qits-projects answered 404 for the work item "+ref+"." {
			t.Fatal(ref, err)
		}
	}
	_, _, err = c.FindWorkItem(t.Context(), "broken")
	if err == nil || err.Error() != "qits-projects answered 502 for the work item broken." {
		t.Fatal(err)
	}
	// A ref that is not an id is never asked for (clients_paths_test.go).
	asked := len(p.all())
	if _, ok, err := c.FindWorkItem(t.Context(), "a/b"); ok || err != nil || len(p.all()) != asked {
		t.Fatal("a/b reached the peer", err)
	}
}

// --- ProjectSlugsTest ---

const (
	slugQits  = "8273c743-e0bb-4d93-90d4-391aa10d9151"
	slugOther = "33333333-3333-7333-8333-333333333333"
)

var slugT0 = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

type slugPeer struct {
	*peer
	mu      sync.Mutex
	listed  map[string]string
	failing bool
}

func newSlugs(t *testing.T) (*ProjectsClient, *slugPeer, *time.Time) {
	s := &slugPeer{listed: map[string]string{slugQits: "qits"}}
	s.peer = servePeer(t, func(*http.Request) (int, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.failing {
			return 503, ""
		}
		var entries []string
		for id, slug := range s.listed {
			entries = append(entries, fmt.Sprintf(`{"project":{"id":%q,"slug":%q}}`, id, slug))
		}
		return 200, `{"entries":[null,{"project":null},{"project":{"id":"x","slug":" "}},` + strings.Join(entries, ",") + `]}`
	})
	now := slugT0
	return &ProjectsClient{URL: s.URL, Now: func() time.Time { return now }}, s, &now
}

func (s *slugPeer) set(id, slug string) { s.mu.Lock(); s.listed[id] = slug; s.mu.Unlock() }
func (s *slugPeer) fail(f bool)         { s.mu.Lock(); s.failing = f; s.mu.Unlock() }

func TestAProjectIDIsNamedByItsSlugAndTheListIsKept(t *testing.T) {
	c, s, _ := newSlugs(t)
	pEq(t, c.ProjectSlug(t.Context(), slugQits), "qits")
	pEq(t, c.ProjectSlug(t.Context(), strings.ToUpper(slugQits)), "qits")
	pEq(t, len(s.all()), 1)
	pEq(t, s.all()[0].path, "/projects/api/projects")
}

func TestAValueThatIsNotAUUIDGoesOutUnchangedAndUnasked(t *testing.T) {
	c, s, _ := newSlugs(t)
	pEq(t, c.ProjectSlug(t.Context(), "qits"), "qits")
	pEq(t, c.ProjectSlug(t.Context(), ""), "")
	pEq(t, len(s.all()), 0)
}

func TestAnUnknownIDIsAskedAgainAtMostOnceAMinute(t *testing.T) {
	c, s, now := newSlugs(t)
	pEq(t, c.ProjectSlug(t.Context(), slugQits), "qits")
	s.set(slugOther, "telemetry")
	pEq(t, c.ProjectSlug(t.Context(), slugOther), slugOther)
	pEq(t, len(s.all()), 1)
	*now = slugT0.Add(time.Minute + time.Second)
	pEq(t, c.ProjectSlug(t.Context(), slugOther), "telemetry")
	pEq(t, len(s.all()), 2)
}

func TestARenamedSlugShowsOnceTheListIsOld(t *testing.T) {
	c, s, now := newSlugs(t)
	pEq(t, c.ProjectSlug(t.Context(), slugQits), "qits")
	s.set(slugQits, "qits-renamed")
	*now = slugT0.Add(15*time.Minute - time.Second)
	pEq(t, c.ProjectSlug(t.Context(), slugQits), "qits")
	*now = slugT0.Add(15*time.Minute + time.Second)
	pEq(t, c.ProjectSlug(t.Context(), slugQits), "qits-renamed")
}

func TestAnOutageKeepsTheIDAndTheLastListWhileItLasts(t *testing.T) {
	c, s, now := newSlugs(t)
	s.fail(true)
	pEq(t, c.ProjectSlug(t.Context(), slugQits), slugQits)
	pEq(t, c.ProjectSlug(t.Context(), slugQits), slugQits)
	pEq(t, len(s.all()), 1)
	s.fail(false)
	*now = slugT0.Add(time.Minute + time.Second)
	pEq(t, c.ProjectSlug(t.Context(), slugQits), "qits")
	s.fail(true)
	*now = slugT0.Add(16*time.Minute + 2*time.Second)
	pEq(t, c.ProjectSlug(t.Context(), slugQits), "qits")
}

// --- the events log (Java HttpRecentEvents) ---

func TestTheLogIsReadInPagesOf200AtMostFive(t *testing.T) {
	since := time.Date(2026, 12, 5, 19, 0, 0, 500_000_000, time.UTC)
	p := servePeer(t, func(q *http.Request) (int, string) {
		page := 0
		if c := q.URL.Query().Get("cursor"); c != "" {
			page, _ = strconv.Atoi(strings.TrimPrefix(c, "c"))
		}
		return 200, fmt.Sprintf(`{"events":[{"id":"e%d","name":"BuildFailed","occurredAt":"2026-12-05T19:00:01Z",`+
			`"payload":"{\"runId\":\"r\"}"},{"id":"o%d","name":"BuildFailed","occurredAt":null,"payload":{"runId":"x"}}],`+
			`"nextCursor":"c%d"}`, page, page, page+1)
	})
	frames, err := (&EventsLog{URL: p.URL + "/", HTTP: machine()}).Since(t.Context(), "BuildFailed", since)
	if err != nil {
		t.Fatal(err)
	}
	calls := p.all()
	pEq(t, len(calls), 5)
	pEq(t, len(frames), 10)
	pEq(t, calls[0].path, "/events/api/events")
	pEq(t, calls[0].bearer, "Bearer machine")
	pEq(t, calls[0].query, "limit=200&name=BuildFailed&order=asc&since=2026-12-05T19%3A00%3A00.500Z")
	has(t, calls[1].query, "cursor=c1")
	has(t, calls[4].query, "cursor=c4")
	at := time.Date(2026, 12, 5, 19, 0, 1, 0, time.UTC)
	pEq(t, frames[0], Frame{ID: "e0", Name: "BuildFailed", OccurredAt: &at, Payload: `{"runId":"r"}`})
	pEq(t, frames[1], Frame{ID: "o0", Name: "BuildFailed", Payload: `{"runId":"x"}`})
}

func TestTheLogStopsAtTheLastPage(t *testing.T) {
	for body, want := range map[string]int{
		`{"events":[{"id":"a"}],"nextCursor":null}`: 1,
		`{"events":[],"nextCursor":"c1"}`:           0,
		`{"events":null}`:                           0,
		`null`:                                      0,
	} {
		p := servePeer(t, func(*http.Request) (int, string) { return 200, body })
		frames, err := (&EventsLog{URL: p.URL}).Since(t.Context(), "E", slugT0)
		if err != nil || len(frames) != want || len(p.all()) != 1 {
			t.Fatalf("%s: %d frames, %d calls, %v", body, len(frames), len(p.all()), err)
		}
	}
}

func TestAnUnreadableLogIsAnError(t *testing.T) {
	for status, body := range map[int]string{503: "", 200: "not json"} {
		p := servePeer(t, func(*http.Request) (int, string) { return status, body })
		if _, err := (&EventsLog{URL: p.URL}).Since(t.Context(), "E", slugT0); err == nil {
			t.Fatal(status)
		}
	}
}
