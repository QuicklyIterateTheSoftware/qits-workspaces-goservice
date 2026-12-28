package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// maxAnswer bounds what a client reads of an answer.
const maxAnswer = 4 << 20

// TokenClient mints workspace tokens at qits-idp (POST /idp/api/tokens), as
// the Java IdpCredentialCommissioner does: with the service's own client id
// and secret as HTTP Basic, which is how qits-idp admits a commissioner.
type TokenClient struct {
	// IdpURL is the idp base, auth.IdpURL(): https://idp.qits.<domain>/idp.
	IdpURL       string
	ClientID     string
	ClientSecret string
	// HTTP sends the requests; http.DefaultClient when nil.
	HTTP *http.Client
	// Patience is how long a mint waits out an idp that is away (transport
	// errors, 401, 403, 5xx), asking again every Pause. 30s and 3s when zero.
	Patience, Pause time.Duration
	Log             *slog.Logger
}

type commissionBody struct {
	ContextKind string            `json:"contextKind"`
	ContextID   string            `json:"contextId"`
	Claims      map[string]string `json:"claims,omitempty"`
	GitRefs     []string          `json:"gitRefs"`
	// ExpiresIn is in seconds; 0: it lives until it is deleted.
	ExpiresIn int64 `json:"expiresIn,omitempty"`
	// UserID is the person that the agent works for: the token ends when they are deleted (qits-5568).
	UserID string `json:"userId,omitempty"`
}

// ErrPersonGone: qits-idp mints no token for an agent of a person who was deleted.
var ErrPersonGone = errors.New("the agent's person was deleted")

// personGone: an answer 409 says that the userId of a commission is nobody's.
func personGone(raw []byte) bool {
	var refusal struct {
		Description string `json:"error_description"`
	}
	return json.Unmarshal(raw, &refusal) == nil && refusal.Description == "no such user"
}

// Commission mints the token of row rowID's container: kind workspace, the
// row id as its context, the project and the workspace's name (workspaceClaim)
// as its claims, and no Git refs (every push is an agent's, on the agent's
// token).
func (c *TokenClient) Commission(ctx context.Context, rowID int64, projectID, workspace string) (Token, error) {
	body := commissionBody{ContextKind: "workspace", ContextID: strconv.FormatInt(rowID, 10), Claims: map[string]string{}, GitRefs: []string{}}
	if projectID != "" {
		body.Claims["project"] = projectID
	}
	if workspace != "" {
		body.Claims["workspace"] = workspace
	}
	raw, _ := json.Marshal(body)
	patience, pause := c.Patience, c.Pause
	if patience <= 0 {
		patience = 30 * time.Second
	}
	if pause <= 0 {
		pause = 3 * time.Second
	}
	deadline := time.Now().Add(patience)
	for {
		tok, retry, err := c.commissionOnce(ctx, raw)
		if err == nil || !retry || time.Now().Add(pause).After(deadline) {
			return tok, err
		}
		select {
		case <-ctx.Done():
			return Token{}, err
		case <-time.After(pause):
		}
	}
}

// CommissionImagePull mints a registry login (imagelogin.go): no claim, no Git ref, and a kind without a role.
func (c *TokenClient) CommissionImagePull(ctx context.Context, reference string) (Token, error) {
	return c.commissionPatiently(ctx, commissionBody{ContextKind: imagePullKind, ContextID: reference, GitRefs: []string{},
		ExpiresIn: int64(imagePullLife / time.Second)})
}

func (c *TokenClient) commissionOnce(ctx context.Context, body []byte) (Token, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokensURL(""), bytes.NewReader(body))
	if err != nil {
		return Token{}, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(c.ClientID, c.ClientSecret)
	res, err := c.client().Do(req)
	if err != nil {
		return Token{}, true, fmt.Errorf("qits-idp could not be asked: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if res.StatusCode == http.StatusConflict && personGone(raw) {
		return Token{}, false, fmt.Errorf("%w: qits-idp answered 409", ErrPersonGone)
	}
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusOK {
		retry := res.StatusCode == 401 || res.StatusCode == 403 || res.StatusCode >= 500
		return Token{}, retry, fmt.Errorf("qits-idp answered %d: %s", res.StatusCode, firstLine(raw))
	}
	var out struct {
		TokenID string `json:"tokenId"`
		Token   string `json:"token"`
		Subject string `json:"subject"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.TokenID == "" || out.Token == "" {
		return Token{}, false, errors.New("qits-idp's answer names no token")
	}
	return Token{ID: out.TokenID, Value: out.Token, Subject: out.Subject}, false, nil
}

// Delete deletes a token (DELETE /idp/api/tokens/{id}). 404 is the outcome
// that was asked for. A failure is logged: the commission reconcile deletes
// the token later.
func (c *TokenClient) Delete(ctx context.Context, tokenID string) {
	if err := c.Revoke(ctx, tokenID); err != nil {
		c.log().Warn("could not delete workspace token; the commission reconcile will", "token", tokenID, "error", err)
	}
}

// Revoke is Delete that answers its failure: nil when qits-idp deleted the
// token or knows no such token (404).
func (c *TokenClient) Revoke(ctx context.Context, tokenID string) error {
	if tokenID == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.tokensURL(tokenID), nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.ClientID, c.ClientSecret)
	res, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("qits-idp could not be asked: %w", err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxAnswer))
	if res.StatusCode >= 300 && res.StatusCode != http.StatusNotFound {
		return fmt.Errorf("qits-idp refused to delete the token: it answered %d", res.StatusCode)
	}
	return nil
}

// List lists the tokens this service minted (GET /idp/api/tokens).
func (c *TokenClient) List(ctx context.Context) ([]TokenView, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.tokensURL(""), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(c.ClientID, c.ClientSecret)
	res, err := c.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("qits-idp could not be asked: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qits-idp answered %d: %s", res.StatusCode, firstLine(raw))
	}
	var out []TokenView
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("qits-idp's token list: %w", err)
	}
	return out, nil
}

func (c *TokenClient) tokensURL(id string) string {
	u := strings.TrimRight(c.IdpURL, "/") + "/api/tokens"
	if id != "" {
		u += "/" + url.PathEscape(id)
	}
	return u
}

func (c *TokenClient) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *TokenClient) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// RepositoryClient reads the repository rows at the githost
// (GET /githost/api/repository-records/{id} and
// GET /githost/api/projects/{project}/repositories[/{name}], qits-3383). qits-projects
// served these reads as /projects/api/repositories/{id} and
// /projects/api/projects/{id}/repositories until its Go service left them to
// the githost (epic qits-3368); asking it there answers 404 for every
// repository, the project's wrapper too (qits-3839). The answers keep
// qits-projects' shape.
type RepositoryClient struct {
	// URL is the githost's origin (QITS_GITHOST_URL).
	URL string
	// HTTP sends the requests with the service's bearer (httpx.NewClient).
	HTTP *http.Client
	// ProjectID is the UUID of the project with this slug, for FindWithProject;
	// found = false when there is none.
	ProjectID func(ctx context.Context, slug string) (id string, found bool, err error)
}

// repositoryRow is a repository row as the githost answers it. Its project is
// read by the slug alone (qits-4950).
type repositoryRow struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ProjectSlug string `json:"projectSlug"`
	MainBranch  string `json:"mainBranch"`
}

func (r *repositoryRow) repository() Repository {
	return Repository{ID: r.ID, Name: r.Name, ProjectSlug: r.ProjectSlug, MainBranch: r.MainBranch}
}

func (c *RepositoryClient) client() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

// Find reads one repository row by its UUID, or by <project>/<name>, whatever
// its archetype: the project's wrapper (PROJECT) is a row like any other. 404 is
// found = false, and Repository.Gone tells whether that proves it gone. It asks the githost alone.
func (c *RepositoryClient) Find(ctx context.Context, key string) (Repository, bool, error) {
	if strings.TrimSpace(key) == "" {
		return Repository{}, false, nil
	}
	path := "/githost/api/repository-records/" + url.PathEscape(key)
	if project, name, named := strings.Cut(key, "/"); named {
		if !PathRef(project) || !segment(name) {
			return Repository{}, false, nil
		}
		path = "/githost/api/projects/" + project + "/repositories/" + url.PathEscape(name)
	}
	u := strings.TrimRight(c.URL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Repository{}, false, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.client().Do(req)
	if err != nil {
		return Repository{}, false, fmt.Errorf("qits-githost could not be asked: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	switch {
	case res.StatusCode == http.StatusNotFound:
		return Repository{Gone: uuid.Validate(key) == nil && noSuchRepository(raw)}, false, nil
	case res.StatusCode != http.StatusOK:
		return Repository{}, false, fmt.Errorf("qits-githost answered %d: %s", res.StatusCode, firstLine(raw))
	}
	var out struct {
		Repository *repositoryRow `json:"repository"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Repository == nil || out.Repository.ID == "" {
		return Repository{}, false, errors.New("qits-githost's answer names no repository")
	}
	return out.Repository.repository(), true, nil
}

// noSuchRepository tells whether a 404 is the githost's own word that it has no such repository, and not
// that of a gateway or of a service that is starting.
func noSuchRepository(raw []byte) bool {
	var answer struct {
		Error string `json:"error"`
	}
	return json.Unmarshal(raw, &answer) == nil && answer.Error == "no-such-repository"
}

// FindWithProject is Find with the project's UUID, read by the row's slug.
func (c *RepositoryClient) FindWithProject(ctx context.Context, key string) (none RepositoryWithProject, _ bool, _ error) {
	repo, found, err := c.Find(ctx, key)
	if err != nil || !found {
		return none, false, err
	}
	out := RepositoryWithProject{Repository: repo}
	if strings.TrimSpace(repo.ProjectSlug) == "" {
		return out, true, nil
	}
	if c.ProjectID == nil {
		err = errors.New("qits-projects is not configured")
	} else {
		out.ProjectID, _, err = c.ProjectID(ctx, repo.ProjectSlug)
	}
	if err != nil {
		return none, false, fmt.Errorf("the project of the repository %s is not known: %w", repo.Name, err)
	}
	return out, true, nil
}

// segment tells whether name is one path segment that stays where it is put.
func segment(name string) bool {
	return strings.TrimSpace(name) != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

// List reads the repository rows of a project, named by its slug or its UUID,
// the wrapper among them.
func (c *RepositoryClient) List(ctx context.Context, project string) ([]Repository, error) {
	if strings.TrimSpace(project) == "" {
		return nil, nil
	}
	u := strings.TrimRight(c.URL, "/") + "/githost/api/projects/" + url.PathEscape(project) + "/repositories"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("qits-githost could not be asked: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qits-githost answered %d: %s", res.StatusCode, firstLine(raw))
	}
	var out struct {
		Entries []struct {
			Repository *repositoryRow `json:"repository"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("qits-githost's repository list is not JSON: %w", err)
	}
	var list []Repository
	for _, e := range out.Entries {
		if e.Repository != nil {
			list = append(list, e.Repository.repository())
		}
	}
	return list, nil
}

// firstLine is the start of an answer, for an error message: text a database
// column takes, whatever the answer was.
func firstLine(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
}
