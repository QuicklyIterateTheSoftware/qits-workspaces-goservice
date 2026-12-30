package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// WorkItem is a work item as qits-projects answers it.
type WorkItem struct {
	// The item is known by its qualified id. Its UUID may be missing (qits-4935).
	ID          string `json:"id"`
	QualifiedID string `json:"qualifiedId"`
	Status      string `json:"status"`
	Archetype   string `json:"archetype"`
	// The project's slug, and its UUID, which may be missing.
	ProjectID   string `json:"projectId"`
	ProjectSlug string `json:"projectSlug,omitempty"`
	Title       string `json:"title,omitempty"`
	// Whether it is blocked and by what; nil for an archetype that cannot be.
	Blocked     *bool   `json:"blocked,omitempty"`
	BlockSource *string `json:"blockSource,omitempty"`
	// The holder; see EntityAssignedEvent.
	Assignee     *string `json:"assignee,omitempty"`
	AssigneeType *string `json:"assigneeType,omitempty"`
	AssigneeID   *string `json:"assigneeId,omitempty"`
	// RESERVED_FOR_HUMAN or CONDITION, and what the item waits for.
	Tags  []string `json:"tags,omitempty"`
	Needs []Need   `json:"needs,omitempty"`
	// When it last changed in any way, as qits-projects writes it.
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// Need is one thing a work item waits for: an item or a release request, which has a qualified id, or a
// branch or a date, which Title says in words.
type Need struct {
	QualifiedID *string `json:"qualifiedId"`
	Title       string  `json:"title"`
	Status      string  `json:"status"`
	Met         bool    `json:"met"`
}

func (w WorkItem) holder() assignee { return assignee{w.Assignee, w.AssigneeType, w.AssigneeID} }

// StandingAgentDecl is a standing agent declared in a project's project.yml
// (returned inside GET /projects/api/projects).
type StandingAgentDecl struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Surface     string `json:"surface"`
}

// ProjectDecl is a project with its declared standing agents.
type ProjectDecl struct {
	Slug           string              `json:"slug"`
	Name           string              `json:"name"`
	StandingAgents []StandingAgentDecl `json:"standingAgents"`
}

// Waiting is the agent-waiting report of a work item
// (POST /projects/api/work/{id}/agent-waiting).
type Waiting struct {
	Waiting   bool    `json:"waiting"`
	Cause     string  `json:"cause"`
	SessionID *string `json:"sessionId"`
	At        int64   `json:"at"`
	WaitingOn *string `json:"waitingOn,omitempty"`
}

// The outcomes of Block.
const (
	Blocked   = "BLOCKED"
	Commented = "COMMENTED"
)

// Projects is what the agents ask qits-projects. *ProjectsClient is one.
type Projects interface {
	// WorkItem reads a work item by its id or qualified id; found = false
	// for an unknown one. An answer without the item's UUID or without its
	// project is an error.
	WorkItem(ctx context.Context, ref string) (WorkItem, bool, error)
	// ReportWaiting says whether the item's agent waits for input. An item
	// qits-projects does not know is no failure.
	ReportWaiting(ctx context.Context, workID string, w Waiting) error
	// Block blocks the item with reason, or says the reason as a comment
	// where qits-projects will not block it: Blocked or Commented.
	Block(ctx context.Context, workID, reason string) (string, error)
	// Repositories lists the repositories of a project, named by its slug or
	// its UUID.
	Repositories(ctx context.Context, project string) ([]lifecycle.Repository, error)
	// ProjectSlug is the slug of the project with this UUID, "" when
	// qits-projects has none.
	ProjectSlug(ctx context.Context, id string) (string, error)
	// ProjectID is the UUID of the project with this slug; found = false when
	// qits-projects lists none. It is only for what has to name a project by its
	// UUID: a token's claim, a lease, a stored row.
	ProjectID(ctx context.Context, slug string) (id string, found bool, err error)
	// ListProjects lists every project with its declared standing agents. A
	// list that is not whole is an error: what it leaves out is retired.
	ListProjects(ctx context.Context) ([]ProjectDecl, error)
	// ListAssignedWork lists the work items of every project that the agent
	// with this id holds. An item whose assignee is a name without an id
	// (qits-5034) is the agent's when it is its name and the item is of project
	// (id or slug), the agent's own. A list that is not whole is an error: the
	// claims on what it leaves out are released.
	ListAssignedWork(ctx context.Context, project string, agentID uuid.UUID, name string) ([]WorkItem, error)
	// ListHeldWork is ListAssignedWork by the agent's id alone, for an agent without a name.
	ListHeldWork(ctx context.Context, agentID uuid.UUID) ([]WorkItem, error)
	// ReassignWork transfers a work item from its current agent holder to toAgentID
	// (PATCH /projects/api/work/{ref}), guarded by expectedAssigneeId (when fromHasID)
	// or expectedAssignee ("agent:"+fromName). Missing items (404) and assignee
	// conflicts (409) return nil so concurrent moves and retries stay safe (qits-6036).
	ReassignWork(ctx context.Context, ref string, fromAgentID uuid.UUID, fromName string, fromHasID bool, toAgentID uuid.UUID) error
}

// ProjectsClient calls qits-projects, as the Java HttpWorkItemLookup,
// HttpAgentWaitingReporter, HttpWorkItemBlocker and HttpRepositoryLookup do.
type ProjectsClient struct {
	// URL is qits-projects' origin.
	URL string
	// GithostURL is the githost's origin, where a project's repositories are
	// listed (Repositories).
	GithostURL string
	// HTTP sends the requests with the service's bearer (httpx.NewClient).
	HTTP *http.Client

	// Rows are this service's own rows, which say a project's ids while qits-projects cannot; nil: it is always
	// asked.
	Rows ProjectRows

	absenceLogged atomic.Bool

	// Now is the clock; nil is time.Now.
	Now func() time.Time

	slugsMu sync.Mutex
	// bySlug holds the projects' UUIDs, and byID their slugs, as they were read. Neither ever changes.
	bySlug, byID map[string]string
	// unknown are the UUIDs without a project, by when that was said.
	unknown map[string]time.Time
}

// ProjectRows tells one id of a project by the other, as far as a row holds both. *store.Queries is one.
type ProjectRows interface {
	FindProjectSlug(ctx context.Context, id string) (string, error)
	FindProjectIDBySlug(ctx context.Context, slug string) (string, error)
}

// maxAnswer bounds what a client reads of an answer.
const maxAnswer = 4 << 20

var errStatus = errors.New("qits-projects answered")

type statusError struct {
	status int
	body   string
	// code and message are the error body's; "" when it has none.
	code, message string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("qits-projects answered %d: %s", e.status, e.body)
}

func (e *statusError) Unwrap() error { return errStatus }

// HTTPStatus is the status of the answer, for a caller that cannot name the type.
func (e *statusError) HTTPStatus() int { return e.status }

func (c *ProjectsClient) do(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("qits-projects could not be asked: %w", err)
	}
	defer res.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		refused := &statusError{status: res.StatusCode, body: firstLine(raw)}
		var said struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &said) == nil {
			refused.code, refused.message = said.Code, said.Message
		}
		return refused
	}
	if out == nil {
		return nil // the status is the answer
	}
	if readErr != nil {
		return fmt.Errorf("qits-projects' answer could not be read: %w", readErr)
	}
	if len(raw) > maxAnswer {
		return fmt.Errorf("qits-projects' answer to %s is refused for its size: it is larger than %d bytes", req.URL.Path, maxAnswer)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func statusOf(err error) int {
	var s *statusError
	if errors.As(err, &s) {
		return s.status
	}
	return 0
}

// noSuchItem tells whether err is qits-projects' 404 that names the work item
// ref as missing: by its code, or, from a qits-projects that sends none, by
// its exact sentence. Any other 404 (a wrong path, a proxy) says nothing of
// the item (qits-4385).
func noSuchItem(err error, ref string) bool {
	var s *statusError
	return errors.As(err, &s) && s.status == http.StatusNotFound &&
		(s.code == "NO_SUCH_ENTITY" || s.code == "" && s.message == "Entity not found: "+ref)
}

func firstLine(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return cut(s, 300)
}

func (c *ProjectsClient) WorkItem(ctx context.Context, ref string) (WorkItem, bool, error) {
	if !lifecycle.PathRef(ref) {
		return WorkItem{}, false, nil // no item has such an id
	}
	var w WorkItem
	err := c.do(ctx, http.MethodGet, "/projects/api/work/"+url.PathEscape(ref), nil, &w)
	if noSuchItem(err, ref) {
		return WorkItem{}, false, nil
	}
	if err != nil {
		return WorkItem{}, false, err
	}
	if err := complete(ref, &w); err != nil {
		return WorkItem{}, false, err
	}
	return w, true, nil
}

func (c *ProjectsClient) ReportWaiting(ctx context.Context, workID string, w Waiting) error {
	if !lifecycle.PathRef(workID) {
		return nil
	}
	err := c.do(ctx, http.MethodPost, "/projects/api/work/"+url.PathEscape(workID)+"/agent-waiting", w, nil)
	if noSuchItem(err, workID) || statusOf(err) == http.StatusMethodNotAllowed {
		// An item it does not know, or a qits-projects without the report: not retried.
		c.absenceLogged.Store(true)
		return nil
	}
	return err
}

func (c *ProjectsClient) Block(ctx context.Context, workID, reason string) (string, error) {
	if !lifecycle.PathRef(workID) {
		return "", errors.New("not a work item's id: " + cut(workID, 200))
	}
	var blocked struct {
		Block *struct {
			Blocked bool `json:"blocked"`
		} `json:"block"`
	}
	err := c.do(ctx, http.MethodPost, "/projects/api/work/"+url.PathEscape(workID)+"/blocked",
		map[string]any{"blocked": true, "reason": reason}, &blocked)
	switch st := statusOf(err); {
	case err == nil:
		if blocked.Block == nil || !blocked.Block.Blocked {
			return "", fmt.Errorf("qits-projects answered work item %s's block without blocking it", workID)
		}
		return Blocked, nil
	case st == 403 || st == 404 || st == 405 || st == 409:
	default:
		return "", err
	}
	if err := c.do(ctx, http.MethodPost, "/projects/api/work/"+url.PathEscape(workID)+"/comments",
		map[string]string{"body": "Blocked: " + reason}, nil); err != nil {
		return "", err
	}
	return Commented, nil
}

// Repositories lists a project's repositories at the githost, which holds
// the rows since qits-projects left them (epic qits-3368, qits-3839).
func (c *ProjectsClient) Repositories(ctx context.Context, project string) ([]lifecycle.Repository, error) {
	return (&lifecycle.RepositoryClient{URL: c.GithostURL, HTTP: c.HTTP}).List(ctx, project)
}

// unknownProjectFor is how long a UUID without a project is not asked for again.
const unknownProjectFor = time.Minute

// ProjectSlug asks the rows, then GET /projects/api/projects/{id}. Only a 404 that names the
// project as missing says that there is none; any other is an error.
func (c *ProjectsClient) ProjectSlug(ctx context.Context, id string) (string, error) {
	if !uuidShaped.MatchString(id) {
		return "", nil // qits-projects would find a project of that name
	}
	id = strings.ToLower(id)
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	c.slugsMu.Lock()
	slug, at := c.byID[id], c.unknown[id]
	c.slugsMu.Unlock()
	if slug != "" || now().Before(at.Add(unknownProjectFor)) {
		return slug, nil
	}
	if c.Rows != nil {
		if slug, err := c.Rows.FindProjectSlug(ctx, id); err == nil && slug != "" {
			c.slugsMu.Lock()
			defer c.slugsMu.Unlock()
			c.know(id, slug)
			return slug, nil
		}
	}
	var answer struct {
		Project struct {
			Slug string `json:"slug"`
		} `json:"project"`
	}
	err := c.do(ctx, http.MethodGet, "/projects/api/projects/"+id, nil, &answer)
	var refused *statusError
	missing := errors.As(err, &refused) && refused.status == http.StatusNotFound && refused.message == "Project not found: "+id
	if err != nil && !missing {
		return "", err
	}
	if slug = strings.TrimSpace(answer.Project.Slug); slug == "" && !missing {
		return "", fmt.Errorf("qits-projects answered the project %s without its slug", id)
	}
	c.slugsMu.Lock()
	defer c.slugsMu.Unlock()
	if missing {
		if c.unknown == nil {
			c.unknown = map[string]time.Time{}
		}
		maps.DeleteFunc(c.unknown, func(_ string, at time.Time) bool { return !now().Before(at.Add(unknownProjectFor)) })
		c.unknown[id] = now()
		return "", nil
	}
	c.know(id, slug)
	return slug, nil
}

// know keeps the ids of a project. slugsMu is held.
func (c *ProjectsClient) know(id, slug string) {
	if c.byID == nil {
		c.byID = map[string]string{}
	}
	if c.bySlug == nil {
		c.bySlug = map[string]string{}
	}
	c.byID[strings.ToLower(id)], c.bySlug[slug] = slug, id
}

// ListProjects lists every project and its declared standing agents (GET
// /projects/api/projects, which answers every project at once). The reconcile
// retires an agent this list does not declare, so a project without its
// standingAgents, or with one it cannot name, is an error (qits-4380).
func (c *ProjectsClient) ListProjects(ctx context.Context) ([]ProjectDecl, error) {
	projects, err := listProjects[ProjectDecl](ctx, c)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if strings.TrimSpace(p.Slug) == "" {
			return nil, errors.New("qits-projects listed a project without its slug")
		}
		if p.StandingAgents == nil {
			return nil, fmt.Errorf("qits-projects listed project %s without its standingAgents", p.Slug)
		}
		for _, a := range p.StandingAgents {
			if strings.TrimSpace(a.Name) == "" {
				return nil, fmt.Errorf("qits-projects listed a standing agent of project %s without its name", p.Slug)
			}
		}
	}
	return projects, nil
}

// listProjects reads the project list, of each project what P holds. An answer
// without its entries (an empty body too), or an entry without its project, is
// an error and not a shorter list.
func listProjects[P any](ctx context.Context, c *ProjectsClient) ([]P, error) {
	var answer struct {
		Entries []struct {
			Project *P `json:"project"`
		} `json:"entries"`
	}
	if err := c.do(ctx, http.MethodGet, "/projects/api/projects", nil, &answer); err != nil {
		return nil, err
	}
	if answer.Entries == nil {
		return nil, errors.New("qits-projects answered the project list without its entries")
	}
	out := make([]P, 0, len(answer.Entries))
	for _, e := range answer.Entries {
		if e.Project == nil {
			return nil, errors.New("qits-projects listed an entry without its project")
		}
		out = append(out, *e.Project)
	}
	return out, nil
}

// assigneeAgent is the assigneeType of an agent.
const assigneeAgent = "AGENT"

// ListAssignedWork reads the items of every project by the agent's id (GET
// /projects/api/work?assigneeId={id}), and those of its own project that have
// its name alone (GET /projects/api/projects/{project}/work?assignee={name}).
// Neither names a limit, so neither answer is cut. A qits-projects without the
// first read answers 404 or 405, which is an error like any other: it never
// means that the agent holds nothing.
func (c *ProjectsClient) ListAssignedWork(ctx context.Context, project string, agentID uuid.UUID, name string) ([]WorkItem, error) {
	if strings.TrimSpace(project) == "" || strings.TrimSpace(name) == "" {
		return nil, errors.New("the assigned work of agent " + agentID.String() + " cannot be read without its project and its name")
	}
	held, err := c.ListHeldWork(ctx, agentID)
	if err != nil {
		return nil, err
	}
	named, err := c.assignedWork(ctx, "/projects/api/projects/"+url.PathEscape(project)+"/work", url.Values{"assignee": {name}}, func(w WorkItem) bool {
		return w.holder().nameAlone() || w.holder().isAgent(agentID)
	})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, w := range held {
		seen[w.ref().String()] = true
	}
	for _, w := range named {
		if !seen[w.ref().String()] {
			held = append(held, w)
		}
	}
	return held, nil
}

// ListHeldWork reads the items of every project by the agent's id.
func (c *ProjectsClient) ListHeldWork(ctx context.Context, agentID uuid.UUID) ([]WorkItem, error) {
	return c.assignedWork(ctx, "/projects/api/work", url.Values{"assigneeId": {agentID.String()}},
		func(w WorkItem) bool { return w.holder().isAgent(agentID) })
}

// ReassignWork transfers a work item to toAgentID when it is still held by the
// departing agent (PATCH /projects/api/work/{ref}, qits-6036). A 404 for the
// item or a 409 (assignee already changed or status froze it) is treated as a
// no-op so retries and concurrent updates do not fail the transition.
func (c *ProjectsClient) ReassignWork(ctx context.Context, ref string, fromAgentID uuid.UUID, fromName string, fromHasID bool, toAgentID uuid.UUID) error {
	if !lifecycle.PathRef(ref) {
		return errors.New("not a work item's id: " + cut(ref, 200))
	}
	if toAgentID == uuid.Nil {
		return errors.New("replacement agent id is required to reassign " + ref)
	}
	body := map[string]any{
		"assigneeType": assigneeAgent,
		"assigneeId":   toAgentID.String(),
	}
	switch {
	case fromHasID && fromAgentID != uuid.Nil:
		body["expectedAssigneeId"] = fromAgentID.String()
	case strings.TrimSpace(fromName) != "":
		body["expectedAssignee"] = "agent:" + strings.TrimSpace(fromName)
	default:
		return errors.New("previous holder id or name is required to reassign " + ref)
	}
	if err := c.do(ctx, http.MethodPatch, "/projects/api/work/"+url.PathEscape(ref), body, nil); err != nil {
		if noSuchItem(err, ref) || statusOf(err) == http.StatusConflict {
			return nil
		}
		return err
	}
	return nil
}

// assignedWork lists the work items at path that query asks for and keep
// takes. A list that is not whole is an error.
func (c *ProjectsClient) assignedWork(ctx context.Context, path string, query url.Values, keep func(WorkItem) bool) ([]WorkItem, error) {
	var answer struct {
		Entities []WorkItem `json:"entities"`
	}
	if err := c.do(ctx, http.MethodGet, path+"?"+query.Encode(), nil, &answer); err != nil {
		return nil, err
	}
	if answer.Entities == nil {
		return nil, errors.New("qits-projects answered the assigned work without its entities")
	}
	out := []WorkItem{}
	for _, w := range answer.Entities {
		if w.ref().IsZero() {
			return nil, errors.New("qits-projects listed an assigned work item without its ids")
		}
		if keep(w) {
			out = append(out, w)
		}
	}
	return out, nil
}
