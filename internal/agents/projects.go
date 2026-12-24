package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// WorkItem is a work item as qits-projects answers it.
type WorkItem struct {
	ID          string `json:"id"`
	QualifiedID string `json:"qualifiedId"`
	Status      string `json:"status"`
	Archetype   string `json:"archetype"`
	// ProjectID is the project's UUID, also when qits-projects names it by ProjectSlug alone.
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
	ID             string              `json:"id"`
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
	// for an unknown one. An answer without the UUIDs of the item and of its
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
	// ProjectSlugs are every project's slug by its id, in lower case.
	ProjectSlugs(ctx context.Context) (map[string]string, error)
	// ListProjects lists every project with its declared standing agents. A
	// list that is not whole is an error: what it leaves out is retired.
	ListProjects(ctx context.Context) ([]ProjectDecl, error)
	// ListAssignedWork lists the work items in project (id or slug) that the
	// agent with this id holds. An item whose assignee is a name without an
	// id (qits-5034) is the agent's when it is its name. A list that is not whole is an error: the claims on what
	// it leaves out are released.
	ListAssignedWork(ctx context.Context, project string, agentID uuid.UUID, name string) ([]WorkItem, error)
}

// ProjectsClient calls qits-projects, as the Java HttpWorkItemLookup,
// HttpAgentWaitingReporter, HttpWorkItemBlocker, HttpRepositoryLookup and
// ProjectSlugs do.
type ProjectsClient struct {
	// URL is qits-projects' origin.
	URL string
	// GithostURL is the githost's origin, where a project's repositories are
	// listed (Repositories).
	GithostURL string
	// HTTP sends the requests with the service's bearer (httpx.NewClient).
	HTTP *http.Client

	absenceLogged atomic.Bool

	slugsMu sync.Mutex
	// bySlug holds the projects' UUIDs as last read. A slug never changes.
	bySlug map[string]string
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
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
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
	if err := c.complete(ctx, ref, &w); err != nil {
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

func (c *ProjectsClient) ProjectSlugs(ctx context.Context) (map[string]string, error) {
	projects, err := c.projects(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, p := range projects {
		if strings.TrimSpace(p.Slug) != "" {
			out[strings.ToLower(p.ID)] = p.Slug
		}
	}
	return out, nil
}

// ListProjects lists every project and its declared standing agents (GET
// /projects/api/projects, which answers every project at once). The reconcile
// retires an agent this list does not declare, so a project without its
// standingAgents, or with one it cannot name, is an error (qits-4380).
func (c *ProjectsClient) ListProjects(ctx context.Context) ([]ProjectDecl, error) {
	projects, err := c.projects(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if p.StandingAgents == nil {
			return nil, fmt.Errorf("qits-projects listed project %s without its standingAgents", p.ID)
		}
		if len(p.StandingAgents) > 0 && strings.TrimSpace(p.Slug) == "" {
			return nil, fmt.Errorf("qits-projects listed project %s with standing agents and without its slug", p.ID)
		}
		for _, a := range p.StandingAgents {
			if strings.TrimSpace(a.Name) == "" {
				return nil, fmt.Errorf("qits-projects listed a standing agent of project %s without its name", p.ID)
			}
		}
	}
	return projects, nil
}

// projects reads the project list. An answer without its entries (an empty
// body too), or an entry without its project's id, is an error and not a
// shorter list.
func (c *ProjectsClient) projects(ctx context.Context) ([]ProjectDecl, error) {
	var answer struct {
		Entries []struct {
			Project ProjectDecl `json:"project"`
		} `json:"entries"`
	}
	if err := c.do(ctx, http.MethodGet, "/projects/api/projects", nil, &answer); err != nil {
		return nil, err
	}
	if answer.Entries == nil {
		return nil, errors.New("qits-projects answered the project list without its entries")
	}
	out := make([]ProjectDecl, 0, len(answer.Entries))
	for _, e := range answer.Entries {
		if strings.TrimSpace(e.Project.ID) == "" {
			return nil, errors.New("qits-projects listed a project without its id")
		}
		out = append(out, e.Project)
	}
	return out, nil
}

// assigneeAgent is the assigneeType of an agent.
const assigneeAgent = "AGENT"

// assignedPage is the most items qits-projects lists when asked for a limit.
const assignedPage = 200

// ListAssignedWork reads the items by the agent's id, and those by its name
// for the ones that have a name alone (GET
// /projects/api/projects/{project}/work?assigneeId={id} and ?assignee={name}).
// A qits-projects from before the ids ignores assigneeId and lists everybody's
// items: they carry no id, so none is taken, and the limit keeps that answer
// small.
func (c *ProjectsClient) ListAssignedWork(ctx context.Context, project string, agentID uuid.UUID, name string) ([]WorkItem, error) {
	if strings.TrimSpace(project) == "" || strings.TrimSpace(name) == "" {
		return nil, nil
	}
	mine := func(w WorkItem) bool { return w.holder().isAgent(agentID) }
	byID := url.Values{"assigneeId": {agentID.String()}}
	limited := url.Values{"assigneeId": byID["assigneeId"], "limit": {strconv.Itoa(assignedPage)}}
	held, err := c.assignedWork(ctx, project, limited, mine)
	if err == nil && len(held) >= assignedPage {
		held, err = c.assignedWork(ctx, project, byID, mine) // there may be more
	}
	if err != nil {
		return nil, err
	}
	named, err := c.assignedWork(ctx, project, url.Values{"assignee": {name}}, func(w WorkItem) bool {
		return w.holder().nameAlone() || mine(w)
	})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, w := range held {
		seen[w.ID] = true
	}
	for _, w := range named {
		if !seen[w.ID] {
			held = append(held, w)
		}
	}
	return held, nil
}

// assignedWork lists the project's work items that query asks for and keep
// takes. A list that is not whole is an error.
func (c *ProjectsClient) assignedWork(ctx context.Context, project string, query url.Values, keep func(WorkItem) bool) ([]WorkItem, error) {
	var answer struct {
		Entities []WorkItem `json:"entities"`
	}
	if err := c.do(ctx, http.MethodGet, "/projects/api/projects/"+url.PathEscape(project)+"/work?"+query.Encode(), nil, &answer); err != nil {
		return nil, err
	}
	if answer.Entities == nil {
		return nil, errors.New("qits-projects answered the assigned work without its entities")
	}
	out := []WorkItem{}
	for _, w := range answer.Entities {
		if strings.TrimSpace(w.ID) == "" {
			return nil, errors.New("qits-projects listed an assigned work item without its id")
		}
		if keep(w) {
			out = append(out, w)
		}
	}
	return out, nil
}
