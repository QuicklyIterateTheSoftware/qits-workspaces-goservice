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
	"strings"
	"sync/atomic"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// WorkItem is a work item as qits-projects answers it.
type WorkItem struct {
	ID          string `json:"id"`
	QualifiedID string `json:"qualifiedId"`
	Status      string `json:"status"`
	Archetype   string `json:"archetype"`
	ProjectID   string `json:"projectId"`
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
	// for an unknown one.
	WorkItem(ctx context.Context, ref string) (WorkItem, bool, error)
	// ReportWaiting says whether the item's agent waits for input. An item
	// qits-projects does not know is no failure.
	ReportWaiting(ctx context.Context, workID string, w Waiting) error
	// Block blocks the item with reason, or says the reason as a comment
	// where qits-projects will not block it: Blocked or Commented.
	Block(ctx context.Context, workID, reason string) (string, error)
	// Repositories lists a project's repositories.
	Repositories(ctx context.Context, projectID string) ([]lifecycle.Repository, error)
	// ProjectSlugs are every project's slug by its id, in lower case.
	ProjectSlugs(ctx context.Context) (map[string]string, error)
}

// ProjectsClient calls qits-projects, as the Java HttpWorkItemLookup,
// HttpAgentWaitingReporter, HttpWorkItemBlocker, HttpRepositoryLookup and
// ProjectSlugs do.
type ProjectsClient struct {
	// URL is qits-projects' origin.
	URL string
	// HTTP sends the requests with the service's bearer (httpx.NewClient).
	HTTP *http.Client

	absenceLogged atomic.Bool
}

// maxAnswer bounds what a client reads of an answer.
const maxAnswer = 4 << 20

var errStatus = errors.New("qits-projects answered")

type statusError struct {
	status int
	body   string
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
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &statusError{status: res.StatusCode, body: firstLine(raw)}
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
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

func firstLine(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return cut(s, 300)
}

func (c *ProjectsClient) WorkItem(ctx context.Context, ref string) (WorkItem, bool, error) {
	if strings.TrimSpace(ref) == "" {
		return WorkItem{}, false, nil
	}
	var w WorkItem
	err := c.do(ctx, http.MethodGet, "/projects/api/work/"+url.PathEscape(ref), nil, &w)
	if statusOf(err) == http.StatusNotFound {
		return WorkItem{}, false, nil
	}
	if err != nil {
		return WorkItem{}, false, err
	}
	return w, w.ID != "", nil
}

func (c *ProjectsClient) ReportWaiting(ctx context.Context, workID string, w Waiting) error {
	if strings.TrimSpace(workID) == "" {
		return nil
	}
	err := c.do(ctx, http.MethodPost, "/projects/api/work/"+url.PathEscape(workID)+"/agent-waiting", w, nil)
	if st := statusOf(err); st == http.StatusNotFound || st == http.StatusMethodNotAllowed {
		// An older qits-projects, or an item it does not know: not retried.
		c.absenceLogged.Store(true)
		return nil
	}
	return err
}

func (c *ProjectsClient) Block(ctx context.Context, workID, reason string) (string, error) {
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

func (c *ProjectsClient) Repositories(ctx context.Context, projectID string) ([]lifecycle.Repository, error) {
	if strings.TrimSpace(projectID) == "" {
		return nil, nil
	}
	var answer struct {
		Entries []struct {
			Repository *struct {
				ID         string `json:"id"`
				Name       string `json:"name"`
				ProjectID  string `json:"projectId"`
				MainBranch string `json:"mainBranch"`
			} `json:"repository"`
		} `json:"entries"`
	}
	if err := c.do(ctx, http.MethodGet, "/projects/api/projects/"+url.PathEscape(projectID)+"/repositories", nil, &answer); err != nil {
		return nil, err
	}
	var out []lifecycle.Repository
	for _, e := range answer.Entries {
		if e.Repository != nil {
			out = append(out, lifecycle.Repository{ID: e.Repository.ID, Name: e.Repository.Name,
				ProjectID: e.Repository.ProjectID, MainBranch: e.Repository.MainBranch})
		}
	}
	return out, nil
}

func (c *ProjectsClient) ProjectSlugs(ctx context.Context) (map[string]string, error) {
	var answer struct {
		Entries []struct {
			Project *struct {
				ID   string `json:"id"`
				Slug string `json:"slug"`
			} `json:"project"`
		} `json:"entries"`
	}
	if err := c.do(ctx, http.MethodGet, "/projects/api/projects", nil, &answer); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range answer.Entries {
		if e.Project != nil && e.Project.ID != "" && strings.TrimSpace(e.Project.Slug) != "" {
			out[strings.ToLower(e.Project.ID)] = e.Project.Slug
		}
	}
	return out, nil
}
