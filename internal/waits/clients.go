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

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// The HTTP clients of the ports: qits-projects, qits-release and qits-events,
// as the Java service's rest clients call them. Each sends with the service's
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
	// ProjectID is the project's UUID; FindWorkItem reads it by the slug when
	// the answer names the project by ProjectSlug alone (qits-4935).
	ProjectID   string `json:"projectId"`
	ProjectSlug string `json:"projectSlug"`
}

// noID tells whether the answer lacks the item's UUID. It is then no "not
// found": the item is there, and the waits cannot be held for it.
func (w *workItemAnswer) noID() bool { return w == nil || w.ID == "" || w.ID == w.QualifiedID }

// The codes qits-projects and qits-release name a missing subject with
// (qits-4385). Versions before it send only the sentence.
const (
	codeNoSuchEntity         = "NO_SUCH_ENTITY"
	codeNoSuchReleaseRequest = "NO_SUCH_RELEASE_REQUEST"
	codeNoSuchStepRun        = "NO_SUCH_STEP_RUN"
)

// noEntity is qits-projects' sentence for a work item it does not know.
func noEntity(ref string) string { return "Entity not found: " + ref }

// namesMissing tells whether a 404's body names the subject as missing: by
// code, or, when it has no code, by the exact sentence. Any other 404 (a wrong
// path, a proxy) says nothing of the subject (qits-4382).
func namesMissing(raw []byte, code, sentence string) bool {
	var said struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	return json.Unmarshal(raw, &said) == nil && (said.Code == code || said.Code == "" && said.Message == sentence)
}

// work reads a work item. Its status is 404 only for an item that is not
// there; a 404 that does not name the item is an error.
func (c *ProjectsClient) work(ctx context.Context, ref string) (int, *workItemAnswer, error) {
	if !lifecycle.PathRef(ref) {
		// No such item can exist: answered as qits-projects would, without a call.
		return http.StatusNotFound, nil, nil
	}
	status, raw, err := doJSON(ctx, c.HTTP, http.MethodGet, c.base()+"/projects/api/work/"+url.PathEscape(ref), nil)
	if err == nil && status == http.StatusNotFound && !namesMissing(raw, codeNoSuchEntity, noEntity(ref)) {
		err = fmt.Errorf("qits-projects answered 404 for the work item %s.", ref)
	}
	if err != nil || status != http.StatusOK {
		return status, nil, err
	}
	var w workItemAnswer
	if err := json.Unmarshal(raw, &w); err != nil {
		return status, nil, fmt.Errorf("qits-projects' answer is not a work item: %w", err)
	}
	return status, &w, nil
}

// FindWorkItem is Java HttpWorkItemLookup: a 404 that names the item as
// missing is not found. An answer without the UUIDs of the item and of its
// project is an error.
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
	case w.noID():
		return WorkItem{}, false, fmt.Errorf("qits-projects answered the work item %s without its technical id", ref)
	}
	project, err := c.projectID(ctx, w.ProjectID, w.ProjectSlug)
	if err != nil {
		return WorkItem{}, false, fmt.Errorf("the project of the work item %s is not known: %w", ref, err)
	}
	return WorkItem{ID: w.ID, QualifiedID: w.QualifiedID, Archetype: w.Archetype, ProjectID: project, ProjectSlug: javaTrim(w.ProjectSlug)}, true, nil
}

// projectID is a project's UUID: id when it is one, else the project's with
// the slug, or with id as its slug, from the project list.
func (c *ProjectsClient) projectID(ctx context.Context, id, slug string) (string, error) {
	if uuidShaped.MatchString(id) {
		return id, nil
	}
	if javaBlank(slug) {
		slug = id
	}
	if slug = javaTrim(slug); slug == "" {
		return "", errors.New("qits-projects named none")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if id, ok := idOfSlug(c.slugs, slug); ok {
		return id, nil // a slug never changes
	}
	read, err := c.readSlugs(ctx)
	if err != nil {
		return "", err
	}
	c.slugs, c.slugsAt = read, c.now()
	if id, ok := idOfSlug(read, slug); ok {
		return id, nil
	}
	return "", errors.New("qits-projects lists no project " + bounded(slug, maxEcho))
}

// idOfSlug is the id whose slug it is, in the slugs by their ids.
func idOfSlug(slugs map[string]string, slug string) (string, bool) {
	for id, s := range slugs {
		if s == slug {
			return id, true
		}
	}
	return "", false
}

// Lifecycles reads qits-projects' registry of archetypes.
func (c *ProjectsClient) Lifecycles(ctx context.Context) (map[string][]string, error) {
	status, raw, err := doJSON(ctx, c.HTTP, http.MethodGet, c.base()+"/projects/api/work/archetypes", nil)
	if err != nil {
		return nil, err
	}
	var registry struct {
		Archetypes []struct {
			Archetype string   `json:"archetype"`
			Lifecycle []string `json:"lifecycle"`
		} `json:"archetypes"`
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("qits-projects answered %d for its archetypes.", status)
	}
	if err := json.Unmarshal(raw, &registry); err != nil {
		return nil, fmt.Errorf("qits-projects' answer is no registry of archetypes: %w", err)
	}
	out := map[string][]string{}
	for _, a := range registry.Archetypes {
		out[a.Archetype] = a.Lifecycle
	}
	return out, nil
}

// ReportWaiting is Java HttpAgentWaitingReporter: a 404 that names the item
// and a 405 are a qits-projects that does not know the item or the API, and no
// failure. Any other 404 is one (qits-4385).
func (c *ProjectsClient) ReportWaiting(ctx context.Context, workID string, w Waiting) error {
	if !lifecycle.PathRef(workID) {
		return fmt.Errorf("%q is not a work item id; not reported", bounded(workID, maxEcho))
	}
	status, raw, err := doJSON(ctx, c.HTTP, http.MethodPost,
		c.base()+"/projects/api/work/"+url.PathEscape(workID)+"/agent-waiting", w)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound && namesMissing(raw, codeNoSuchEntity, noEntity(workID)) {
		return nil
	}
	if status/100 != 2 && status != http.StatusMethodNotAllowed {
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

// HTTPResolver is Java HttpWaitSubjectResolver: work items in qits-projects;
// release requests, branches and CI step runs in qits-release (qits-4063:
// qits-ci, which ran CI runs before, is retired). It asks for no project: the
// ids are unique on the platform (qits-5074).
type HTTPResolver struct {
	ProjectsURL string
	ReleaseURL  string
	HTTP        *http.Client
	// When a step run should have finished.
	OverdueFactor    float64
	OverdueGrace     time.Duration
	UnpredictedAfter time.Duration
	Now              func() time.Time
}

// Resolve looks the subject up; OTHER and a timer resolve to nothing.
func (r *HTTPResolver) Resolve(ctx context.Context, kind, ref string) (*Resolved, error) {
	switch kind {
	case apigen.WaitSubjectKindReleaseRequest.String():
		return r.releaseRequest(ctx, ref)
	case apigen.WaitSubjectKindWorkItem.String(), apigen.WaitSubjectKindComments.String():
		return r.workItem(ctx, kind, ref)
	case apigen.WaitSubjectKindCiRun.String():
		return r.stepRun(ctx, ref)
	case apigen.WaitSubjectKindBranch.String():
		return r.branch(ctx, ref)
	}
	return nil, nil
}

// get is one call with every failure as one sentence naming the provider
// and the subject. code and gone are the code and the sentence the provider
// names the subject as missing with (namesMissing). Only a 404 that says it is
// NotFound, which ends the wait; any other 404 (a wrong path, a proxy) is a
// failure that is asked again (qits-4382). Both are "" when the provider never
// says so.
func (r *HTTPResolver) get(ctx context.Context, provider, subject, u, code, gone string, into any) error {
	status, raw, err := doJSON(ctx, r.HTTP, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("%s did not answer for the %s: %s", provider, subject, describe(err))
	}
	if status == http.StatusNotFound && code != "" && namesMissing(raw, code, gone) {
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

// releaseRequest reads a release request by its qualified id, which every one has; an answer without
// it is a failure that is asked again. A wait's subject_id stays as it is (qits-4925): older versions
// wrote the request's UUID there.
func (r *HTTPResolver) releaseRequest(ctx context.Context, ref string) (*Resolved, error) {
	var answer struct {
		Request *struct {
			QualifiedID string   `json:"qualifiedId"`
			State       string   `json:"state"`
			UpdatedAt   javaTime `json:"updatedAt"`
			Detail      string   `json:"detail"`
		} `json:"request"`
	}
	// qits-release also takes the start of a uuid and words like open; no event names a request so.
	if !lifecycle.PathRef(ref) || !qualifiedRequest.MatchString(ref) && !wholeUUID.MatchString(ref) {
		return nil, NotFound("qits-release knows no release request " + ref + ".")
	}
	u := strings.TrimRight(r.ReleaseURL, "/") + "/release/api/repositories/-/release-requests/" + url.PathEscape(ref)
	if err := r.get(ctx, "qits-release", "release request "+ref, u,
		codeNoSuchReleaseRequest, "No release request "+ref+".", &answer); err != nil {
		return nil, err
	}
	q := answer.Request
	if q == nil || javaBlank(q.QualifiedID) {
		return nil, errors.New("qits-release answered no release request for " + ref + ".")
	}
	return &Resolved{SubjectQualifiedID: q.QualifiedID, State: q.State, StateAt: q.UpdatedAt.t, Detail: q.Detail}, nil
}

func (r *HTTPResolver) workItem(ctx context.Context, kind, ref string) (*Resolved, error) {
	var w workItemAnswer
	if !lifecycle.PathRef(ref) {
		return nil, NotFound("qits-projects knows no work item " + ref + ".")
	}
	u := strings.TrimRight(r.ProjectsURL, "/") + "/projects/api/work/" + url.PathEscape(ref)
	if err := r.get(ctx, "qits-projects", "work item "+ref, u, codeNoSuchEntity, noEntity(ref), &w); err != nil {
		return nil, err
	}
	if w.noID() {
		return nil, errors.New("qits-projects answered no work item for " + ref + ".")
	}
	if kind == apigen.WaitSubjectKindComments.String() {
		return &Resolved{SubjectID: w.ID, SubjectQualifiedID: w.QualifiedID}, nil
	}
	return &Resolved{SubjectID: w.ID, SubjectQualifiedID: w.QualifiedID, State: w.Status, StateAt: w.UpdatedAt.t}, nil
}

// stepRun is the part of qits-release's step run (getProjectReleaseStep)
// a wait reads.
type stepRun struct {
	ID              *int64   `json:"id"`
	State           string   `json:"state"`
	QueuedAt        javaTime `json:"queuedAt"`
	StartedAt       javaTime `json:"startedAt"`
	FinishedAt      javaTime `json:"finishedAt"`
	ExpectedSeconds *int64   `json:"expectedSeconds"`
}

// stepRun looks up a CI step run at qits-release.
func (r *HTTPResolver) stepRun(ctx context.Context, ref string) (*Resolved, error) {
	if _, err := strconv.ParseInt(ref, 10, 64); err != nil || !lifecycle.PathRef(ref) {
		return nil, NotFound("qits-release knows no step run " + ref + ".")
	}
	var answer struct {
		Step *stepRun `json:"step"`
	}
	u := strings.TrimRight(r.ReleaseURL, "/") + "/release/api/projects/-/steps/" + url.PathEscape(ref)
	if err := r.get(ctx, "qits-release", "step run "+ref, u, codeNoSuchStepRun, "No step run "+ref+" here.", &answer); err != nil {
		return nil, err
	}
	run := answer.Step
	if run == nil || run.ID == nil {
		return nil, errors.New("qits-release answered no step run for " + ref + ".")
	}
	at := run.FinishedAt.t
	if at == nil {
		at = run.StartedAt.t
	}
	if at == nil {
		at = run.QueuedAt.t
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	by := expectedBy(*run, now, r.OverdueFactor, r.OverdueGrace, r.UnpredictedAfter)
	return &Resolved{SubjectID: strconv.FormatInt(*run.ID, 10), State: run.State, StateAt: at, ExpectedBy: &by}, nil
}

// expectedBy is when a step run should have finished: with a prediction
// (qits-release's expectedSeconds), (startedAt or now) + factor × the
// prediction + grace; without, (queuedAt or now) + unpredicted.
func expectedBy(run stepRun, now time.Time, factor float64, grace, unpredicted time.Duration) time.Time {
	if run.ExpectedSeconds != nil {
		from := now
		if run.StartedAt.t != nil {
			from = *run.StartedAt.t
		}
		predicted := float64(*run.ExpectedSeconds) * float64(time.Second)
		return from.Add(time.Duration(math.Round(factor * predicted))).Add(grace)
	}
	from := now
	if run.QueuedAt.t != nil {
		from = *run.QueuedAt.t
	}
	return from.Add(unpredicted)
}

func (r *HTTPResolver) branch(ctx context.Context, ref string) (*Resolved, error) {
	q := url.Values{"branch": {ref}}
	var answer *struct {
		Everywhere string `json:"everywhere"`
		Deliveries []*struct {
			Repository  string   `json:"repository"`
			ProjectSlug string   `json:"projectSlug"`
			Step        string   `json:"step"`
			QualifiedID string   `json:"qualifiedId"`
			RunID       string   `json:"runId"`
			ChangedAt   javaTime `json:"changedAt"`
		} `json:"deliveries"`
	}
	u := strings.TrimRight(r.ReleaseURL, "/") + "/release/api/branch-deliveries?" + q.Encode()
	// A branch it does not follow is a 200 with no deliveries, never a 404.
	if err := r.get(ctx, "qits-release", "deliveries of branch "+ref, u, "", "", &answer); err != nil {
		return nil, err
	}
	if answer == nil || answer.Deliveries == nil {
		return nil, errors.New("qits-release answered no deliveries for branch " + ref + ".")
	}
	b := &Branch{Everywhere: answer.Everywhere}
	for _, d := range answer.Deliveries {
		if d != nil {
			b.Deliveries = append(b.Deliveries, Delivery{Repository: d.Repository, ProjectSlug: d.ProjectSlug, Step: d.Step,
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
