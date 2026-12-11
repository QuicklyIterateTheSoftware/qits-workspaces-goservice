package waits

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The HTTP clients of the ports: qits-projects, qits-ci and qits-events, as
// the Java service's rest clients call them. Each sends with the service's
// bearer (httpx.NewClient).

const maxAnswer = 4 << 20

func doJSON(ctx context.Context, hc *http.Client, method, u string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	return res.StatusCode, raw, err
}

// getRun is the one call to qits-ci, a run (GET /ci/api/runs/{id}). It is apart from doJSON, which
// calls qits-projects, so the call guard (internal/contracts) holds each provider's calls to its own
// pact.
func getRun(ctx context.Context, hc *http.Client, u string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	return res.StatusCode, raw, err
}

// javaTime reads an Instant as Jackson does; nil when absent or unreadable.
type javaTime struct{ t *time.Time }

func (j *javaTime) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			j.t = &t
		}
		return nil
	}
	var n float64
	if json.Unmarshal(b, &n) == nil && !math.IsNaN(n) {
		sec, frac := math.Modf(n)
		t := time.Unix(int64(sec), int64(frac*1e9)).UTC()
		j.t = &t
	}
	return nil
}

// ProjectsClient is qits-projects: work items, the agent-waiting report,
// release requests, branch deliveries, and the project slugs.
type ProjectsClient struct {
	URL  string
	HTTP *http.Client
	// Now is the clock of the caches; nil is time.Now.
	Now func() time.Time

	mu         sync.Mutex
	qualified  map[string]heldName
	slugs      map[string]string
	slugsAt    time.Time
	slugsTried time.Time
}

func (c *ProjectsClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *ProjectsClient) base() string { return strings.TrimRight(c.URL, "/") }

type workItemAnswer struct {
	ID          string   `json:"id"`
	QualifiedID string   `json:"qualifiedId"`
	Status      string   `json:"status"`
	UpdatedAt   javaTime `json:"updatedAt"`
	Archetype   string   `json:"archetype"`
	ProjectID   string   `json:"projectId"`
}

// refGrammar is the ids a lookup puts in a path: a qualified id such as
// qits-123 or qits-ci-service-rr-7, or a uuid. It holds no '.', '/', '%' or
// space, so no ref can change the path of a call made with the service's
// bearer ("." and ".." are not escaped by url.PathEscape).
var refGrammar = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,199}$`)

// pathRef tells whether ref may be a path segment of a lookup.
func pathRef(ref string) bool { return refGrammar.MatchString(ref) }

func (c *ProjectsClient) work(ctx context.Context, ref string) (int, *workItemAnswer, error) {
	if !pathRef(ref) {
		// No such item can exist: answered as qits-projects would, without a call.
		return http.StatusNotFound, nil, nil
	}
	status, raw, err := doJSON(ctx, c.HTTP, http.MethodGet, c.base()+"/projects/api/work/"+url.PathEscape(ref), nil)
	if err != nil || status != http.StatusOK {
		return status, nil, err
	}
	var w workItemAnswer
	if err := json.Unmarshal(raw, &w); err != nil {
		return status, nil, fmt.Errorf("qits-projects' answer is not a work item: %w", err)
	}
	return status, &w, nil
}

// FindWorkItem is Java HttpWorkItemLookup: a 404 or an answer with no id is
// not found.
func (c *ProjectsClient) FindWorkItem(ctx context.Context, ref string) (WorkItem, bool, error) {
	status, w, err := c.work(ctx, ref)
	if err != nil {
		return WorkItem{}, false, err
	}
	switch {
	case status == http.StatusNotFound:
		return WorkItem{}, false, nil
	case status != http.StatusOK:
		return WorkItem{}, false, fmt.Errorf("qits-projects answered %d for the work item %s.", status, ref)
	case w == nil || w.ID == "":
		return WorkItem{}, false, nil
	}
	return WorkItem{ID: w.ID, QualifiedID: w.QualifiedID, Archetype: w.Archetype, ProjectID: w.ProjectID}, true, nil
}

// ReportWaiting is Java HttpAgentWaitingReporter: 404 and 405 are a
// qits-projects that does not know the item or the API, and not retried.
func (c *ProjectsClient) ReportWaiting(ctx context.Context, workID string, w Waiting) error {
	if !pathRef(workID) {
		return fmt.Errorf("%q is not a work item id; not reported", bounded(workID, maxEcho))
	}
	status, _, err := doJSON(ctx, c.HTTP, http.MethodPost,
		c.base()+"/projects/api/work/"+url.PathEscape(workID)+"/agent-waiting", w)
	if err != nil {
		return err
	}
	if status/100 != 2 && status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
		return fmt.Errorf("qits-projects answered %d to work item %s's agent-waiting report", status, workID)
	}
	return nil
}

// WorkQualifiedID is Java EventTwins' work twin, kept ten minutes.
func (c *ProjectsClient) WorkQualifiedID(ctx context.Context, workID string) string {
	now := c.now()
	c.mu.Lock()
	held, ok := c.qualified[workID]
	c.mu.Unlock()
	if ok && now.Before(held.until) {
		return held.name
	}
	status, w, err := c.work(ctx, workID)
	if err != nil || status != http.StatusOK || w == nil || w.QualifiedID == "" {
		return held.name
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.qualified == nil || len(c.qualified) > 10_000 {
		c.qualified = map[string]heldName{}
	}
	c.qualified[workID] = heldName{w.QualifiedID, now.Add(10 * time.Minute)}
	return w.QualifiedID
}

var uuidShaped = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ProjectSlug is Java ProjectSlugs.logicalId: the project's slug from the
// project list (read again after 15 minutes, at most once a minute); the id
// itself when it is not a uuid or no slug is known.
func (c *ProjectsClient) ProjectSlug(ctx context.Context, projectID string) string {
	if !uuidShaped.MatchString(projectID) {
		return projectID
	}
	key := strings.ToLower(projectID)
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if slug, ok := c.slugs[key]; ok && !now.After(c.slugsAt.Add(15*time.Minute)) {
		return slug
	}
	if c.slugsTried.IsZero() || !now.Before(c.slugsTried.Add(time.Minute)) {
		c.slugsTried = now
		if read, err := c.readSlugs(ctx); err == nil {
			c.slugs, c.slugsAt = read, now
		}
	}
	if slug, ok := c.slugs[key]; ok {
		return slug
	}
	return projectID
}

func (c *ProjectsClient) readSlugs(ctx context.Context) (map[string]string, error) {
	status, raw, err := doJSON(ctx, c.HTTP, http.MethodGet, c.base()+"/projects/api/projects", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("qits-projects answered %d", status)
	}
	var answer struct {
		Entries []*struct {
			Project *struct {
				ID   string `json:"id"`
				Slug string `json:"slug"`
			} `json:"project"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, err
	}
	read := map[string]string{}
	for _, e := range answer.Entries {
		if e != nil && e.Project != nil && e.Project.ID != "" && strings.TrimSpace(e.Project.Slug) != "" {
			read[strings.ToLower(e.Project.ID)] = e.Project.Slug
		}
	}
	return read, nil
}

// HTTPResolver is Java HttpWaitSubjectResolver: release requests, work items
// and branches in qits-projects (or qits-release when ReleaseURL is set), runs
// in qits-ci.
type HTTPResolver struct {
	ProjectsURL string
	ReleaseURL  string
	CIURL       string
	HTTP        *http.Client
	// When a run should have finished.
	OverdueFactor    float64
	OverdueGrace     time.Duration
	UnpredictedAfter time.Duration
	Now              func() time.Time
}

// Resolve looks the subject up; OTHER and a timer resolve to nothing.
func (r *HTTPResolver) Resolve(ctx context.Context, kind, ref, projectID string) (*Resolved, error) {
	switch kind {
	case KindReleaseRequest:
		return r.releaseRequest(ctx, ref, projectID)
	case KindWorkItem, KindComments:
		return r.workItem(ctx, kind, ref)
	case KindCIRun:
		return r.run(ctx, ref)
	case KindBranch:
		return r.branch(ctx, ref, projectID)
	}
	return nil, nil
}

// get is one call with every failure as one sentence naming the provider
// and the subject.
func (r *HTTPResolver) get(ctx context.Context, provider, subject, u string, into any) error {
	var (
		status int
		raw    []byte
		err    error
	)
	if provider == "qits-ci" {
		status, raw, err = getRun(ctx, r.HTTP, u)
	} else {
		status, raw, err = doJSON(ctx, r.HTTP, http.MethodGet, u, nil)
	}
	if err != nil {
		return fmt.Errorf("%s did not answer for the %s: %s", provider, subject, describe(err))
	}
	if status == http.StatusNotFound {
		return NotFound(provider + " knows no " + subject + ".")
	}
	if status/100 != 2 {
		return fmt.Errorf("%s answered %d for the %s.", provider, status, subject)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("%s did not answer for the %s: %s", provider, subject, describe(err))
	}
	return nil
}

func describe(err error) string {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			break
		}
		err = next
	}
	return err.Error()
}

func (r *HTTPResolver) releaseRequest(ctx context.Context, ref, projectID string) (*Resolved, error) {
	if javaBlank(projectID) {
		return nil, errors.New("The release request " + ref + " was not looked up: qits-projects did not name the agent's project.")
	}
	var answer struct {
		Request *struct {
			ID          string   `json:"id"`
			QualifiedID string   `json:"qualifiedId"`
			State       string   `json:"state"`
			UpdatedAt   javaTime `json:"updatedAt"`
			Detail      string   `json:"detail"`
		} `json:"request"`
	}
	if !pathRef(projectID) {
		return nil, errors.New("The release request " + ref + " was not looked up: qits-projects did not name the agent's project.")
	}
	if !pathRef(ref) {
		return nil, NotFound("qits-projects knows no release request " + ref + ".")
	}
	base, apiPrefix, provider := strings.TrimRight(r.ProjectsURL, "/"), "/projects/api", "qits-projects"
	if r.ReleaseURL != "" {
		base, apiPrefix, provider = strings.TrimRight(r.ReleaseURL, "/"), "/release/api", "qits-release"
	}
	u := base + apiPrefix + "/projects/" + url.PathEscape(projectID) +
		"/release-requests/" + url.PathEscape(ref)
	if err := r.get(ctx, provider, "release request "+ref, u, &answer); err != nil {
		return nil, err
	}
	q := answer.Request
	if q == nil || q.ID == "" {
		return nil, errors.New("qits-projects answered no release request for " + ref + ".")
	}
	return &Resolved{SubjectID: q.ID, SubjectQualifiedID: q.QualifiedID, State: q.State, StateAt: q.UpdatedAt.t,
		Detail: q.Detail}, nil
}

func (r *HTTPResolver) workItem(ctx context.Context, kind, ref string) (*Resolved, error) {
	var w workItemAnswer
	if !pathRef(ref) {
		return nil, NotFound("qits-projects knows no work item " + ref + ".")
	}
	u := strings.TrimRight(r.ProjectsURL, "/") + "/projects/api/work/" + url.PathEscape(ref)
	if err := r.get(ctx, "qits-projects", "work item "+ref, u, &w); err != nil {
		return nil, err
	}
	if w.ID == "" {
		return nil, errors.New("qits-projects answered no work item for " + ref + ".")
	}
	if kind == KindComments {
		return &Resolved{SubjectID: w.ID, SubjectQualifiedID: w.QualifiedID}, nil
	}
	return &Resolved{SubjectID: w.ID, SubjectQualifiedID: w.QualifiedID, State: w.Status, StateAt: w.UpdatedAt.t}, nil
}

type ciRun struct {
	ID                          string   `json:"id"`
	Status                      string   `json:"status"`
	CreatedAt                   javaTime `json:"createdAt"`
	StartedAt                   javaTime `json:"startedAt"`
	FinishedAt                  javaTime `json:"finishedAt"`
	ExpectedStepDurationsMillis []*int64 `json:"expectedStepDurationsMillis"`
}

func (r *HTTPResolver) run(ctx context.Context, ref string) (*Resolved, error) {
	var run ciRun
	if !pathRef(ref) {
		return nil, NotFound("qits-ci knows no run " + ref + ".")
	}
	u := strings.TrimRight(r.CIURL, "/") + "/ci/api/runs/" + url.PathEscape(ref)
	if err := r.get(ctx, "qits-ci", "run "+ref, u, &run); err != nil {
		return nil, err
	}
	if run.ID == "" {
		return nil, errors.New("qits-ci answered no run for " + ref + ".")
	}
	at := run.FinishedAt.t
	if at == nil {
		at = run.StartedAt.t
	}
	if at == nil {
		at = run.CreatedAt.t
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	by := expectedBy(run, now, r.OverdueFactor, r.OverdueGrace, r.UnpredictedAfter)
	return &Resolved{SubjectID: run.ID, State: run.Status, StateAt: at, ExpectedBy: &by}, nil
}

// expectedBy is when a run should have finished: with a prediction,
// (startedAt or now) + factor × the steps + grace; without, (createdAt or
// now) + unpredicted.
func expectedBy(run ciRun, now time.Time, factor float64, grace, unpredicted time.Duration) time.Time {
	if len(run.ExpectedStepDurationsMillis) > 0 {
		var predicted int64
		for _, s := range run.ExpectedStepDurationsMillis {
			if s != nil {
				predicted += *s
			}
		}
		from := now
		if run.StartedAt.t != nil {
			from = *run.StartedAt.t
		}
		return from.Add(time.Duration(math.Round(factor*float64(predicted))) * time.Millisecond).Add(grace)
	}
	from := now
	if run.CreatedAt.t != nil {
		from = *run.CreatedAt.t
	}
	return from.Add(unpredicted)
}

func (r *HTTPResolver) branch(ctx context.Context, ref, projectID string) (*Resolved, error) {
	q := url.Values{"branch": {ref}}
	if !javaBlank(projectID) {
		q.Set("project", projectID)
	}
	var answer *struct {
		Everywhere string `json:"everywhere"`
		Deliveries []*struct {
			Repository  string   `json:"repository"`
			Step        string   `json:"step"`
			QualifiedID string   `json:"qualifiedId"`
			RunID       string   `json:"runId"`
			ChangedAt   javaTime `json:"changedAt"`
		} `json:"deliveries"`
	}
	base, apiPrefix, provider := strings.TrimRight(r.ProjectsURL, "/"), "/projects/api", "qits-projects"
	if r.ReleaseURL != "" {
		base, apiPrefix, provider = strings.TrimRight(r.ReleaseURL, "/"), "/release/api", "qits-release"
	}
	u := base + apiPrefix + "/branch-deliveries?" + q.Encode()
	if err := r.get(ctx, provider, "deliveries of branch "+ref, u, &answer); err != nil {
		return nil, err
	}
	if answer == nil {
		return nil, errors.New("qits-projects answered no deliveries for branch " + ref + ".")
	}
	b := &Branch{Everywhere: answer.Everywhere}
	for _, d := range answer.Deliveries {
		if d != nil {
			b.Deliveries = append(b.Deliveries, Delivery{Repository: d.Repository, Step: d.Step,
				QualifiedID: d.QualifiedID, RunID: d.RunID, ChangedAt: d.ChangedAt.t})
		}
	}
	return &Resolved{Branch: b}, nil
}

// EventsLog is Java HttpRecentEvents: qits-events' list API, oldest first,
// pages of 200, at most five pages.
type EventsLog struct {
	URL  string
	HTTP *http.Client
}

const (
	logPage     = 200
	logMaxPages = 5
)

// Since reads the events of name from since on.
func (l *EventsLog) Since(ctx context.Context, name string, since time.Time) ([]Frame, error) {
	var out []Frame
	cursor := ""
	for page := 0; page < logMaxPages; page++ {
		q := url.Values{"order": {"asc"}, "name": {name}, "since": {javaInstant(since)}, "limit": {strconv.Itoa(logPage)}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(l.URL, "/")+"/events/api/events?"+q.Encode(), nil)
		if err != nil {
			return out, err
		}
		req.Header.Set("Accept", "application/json")
		hc := l.HTTP
		if hc == nil {
			hc = http.DefaultClient
		}
		res, err := hc.Do(req)
		if err != nil {
			return out, err
		}
		raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
		res.Body.Close()
		if err != nil {
			return out, err
		}
		status := res.StatusCode
		if status != http.StatusOK {
			return out, fmt.Errorf("qits-events answered %d", status)
		}
		var answer *struct {
			Events []struct {
				ID         string          `json:"id"`
				Name       string          `json:"name"`
				OccurredAt javaTime        `json:"occurredAt"`
				Payload    json.RawMessage `json:"payload"`
			} `json:"events"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &answer); err != nil {
			return out, fmt.Errorf("qits-events' answer is not a page of events: %w", err)
		}
		if answer == nil || answer.Events == nil {
			break
		}
		for _, e := range answer.Events {
			out = append(out, Frame{ID: e.ID, Name: e.Name, OccurredAt: e.OccurredAt.t, Payload: payloadText(e.Payload)})
		}
		cursor = answer.NextCursor
		if cursor == "" || len(answer.Events) == 0 {
			break
		}
	}
	return out, nil
}

// payloadText is the payload as the Java record binds it to a String: a JSON
// string's text, or the raw JSON of anything else.
func payloadText(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return ""
	}
	if t[0] == '"' {
		var s string
		if json.Unmarshal(t, &s) == nil {
			return s
		}
	}
	return string(t)
}
