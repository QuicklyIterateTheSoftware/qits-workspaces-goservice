package lifecycle

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// AgentConfigurationPath is where the workspace daemon writes the injected
// agent-configuration document at boot.
const AgentConfigurationPath = "/tmp/qits/agent-configuration.json"

// AgentConfigurationDocument matches GET /projects/api/agent-configuration/document
// field-for-field (qits-projects-goservice golden master).
type AgentConfigurationDocument struct {
	Version     int                         `json:"version"`
	GeneratedAt string                      `json:"generatedAt"`
	Surfaces    []AgentSurfaceDocumentEntry `json:"surfaces"`
}

// AgentSurfaceDocumentEntry pairs a surface configuration with its resolved external MCP servers.
type AgentSurfaceDocumentEntry struct {
	Configuration      AgentSurfaceConfiguration `json:"configuration"`
	ExternalMcpServers []AgentResolvedMcpServer  `json:"externalMcpServers"`
}

// AgentSurfaceConfiguration is one surface's configuration block.
type AgentSurfaceConfiguration struct {
	Surface            string                 `json:"surface"`
	Harness            string                 `json:"harness"`
	Model              string                 `json:"model"`
	Effort             string                 `json:"effort"`
	RemoteControl      bool                   `json:"remoteControl"`
	PermissionMode     string                 `json:"permissionMode"`
	ActivityTracking   bool                   `json:"activityTracking"`
	SystemPrompt       string                 `json:"systemPrompt"`
	InitialPrompt      string                 `json:"initialPrompt"`
	McpServers         []AgentMcpAttachment   `json:"mcpServers"`
	ExternalMcpServers []AgentMcpCatalogEntry `json:"externalMcpServers"`
	DisabledPlugins    []string               `json:"disabledPlugins"`
	Shipped            bool                   `json:"shipped"`
}

// AgentMcpAttachment is a built-in MCP server attachment.
type AgentMcpAttachment struct {
	Server           string   `json:"server"`
	NarrowProject    bool     `json:"narrowProject"`
	NarrowRepository bool     `json:"narrowRepository"`
	NarrowWorkspace  bool     `json:"narrowWorkspace"`
	ReadOnly         bool     `json:"readOnly"`
	AllowedTools     []string `json:"allowedTools"`
}

// AgentMcpCatalogEntry is an external MCP server catalog entry on a surface configuration.
type AgentMcpCatalogEntry struct {
	Key           string   `json:"key"`
	DisplayName   string   `json:"displayName"`
	URL           string   `json:"url"`
	HeaderName    string   `json:"headerName"`
	CredentialKey string   `json:"credentialKey"`
	AllowedTools  []string `json:"allowedTools"`
	AttachedBy    []string `json:"attachedBy"`
}

// AgentResolvedMcpServer is a resolved external MCP server with its header value.
type AgentResolvedMcpServer struct {
	Key          string   `json:"key"`
	URL          string   `json:"url"`
	HeaderName   string   `json:"headerName"`
	HeaderValue  string   `json:"headerValue"`
	AllowedTools []string `json:"allowedTools"`
}

// InitialPrompt returns the configured initialPrompt for surface, or "" if absent.
func (d AgentConfigurationDocument) InitialPrompt(surface string) string {
	for _, s := range d.Surfaces {
		if strings.EqualFold(strings.TrimSpace(s.Configuration.Surface), strings.TrimSpace(surface)) {
			return s.Configuration.InitialPrompt
		}
	}
	return ""
}

// AgentConfigurationResult carries both the raw JSON document (for verbatim container
// env injection) and its parsed form (for reading initialPrompt, etc.).
type AgentConfigurationResult struct {
	Raw      string
	Document AgentConfigurationDocument
}

// AgentConfigurations fetches the agent-configuration document from qits-projects.
type AgentConfigurations interface {
	Fetch(ctx context.Context) (AgentConfigurationResult, error)
}

// AgentConfigurationClient calls GET /projects/api/agent-configuration/document
// with the service's qits:system bearer token.
type AgentConfigurationClient struct {
	// URL is qits-projects' origin (QITS_PROJECTS_URL).
	URL string
	// HTTP sends the requests with the service's bearer (httpx.NewClient).
	HTTP *http.Client
	// Patience is how long a fetch waits out a qits-projects that is away
	// (transport errors, 401, 403, 5xx), its last attempt included, asking again
	// every Pause. Attempt is the limit of one attempt. 15s, 3s and 5s when zero.
	Patience, Pause, Attempt time.Duration
}

func (c *AgentConfigurationClient) client() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

// Fetch retrieves GET /projects/api/agent-configuration/document. Its error is
// shown to people (workspace.agent_configuration_error), so it never quotes the
// document, which holds credentials.
func (c *AgentConfigurationClient) Fetch(ctx context.Context) (AgentConfigurationResult, error) {
	if strings.TrimSpace(c.URL) == "" {
		return AgentConfigurationResult{}, fmt.Errorf("qits-projects URL is not configured")
	}
	patience := cmp.Or(max(c.Patience, 0), 15*time.Second)
	pause := cmp.Or(max(c.Pause, 0), 3*time.Second)
	attempt := cmp.Or(max(c.Attempt, 0), 5*time.Second)
	deadline := time.Now().Add(patience)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var before error
	for {
		res, retry, err := c.fetchOnce(ctx, attempt)
		if err != nil && before != nil && ctx.Err() != nil {
			// The patience cut this attempt: what the one before met says more.
			return AgentConfigurationResult{}, before
		}
		before = err
		if err == nil || !retry || time.Now().Add(pause).After(deadline) {
			return res, err
		}
		select {
		case <-ctx.Done():
			return AgentConfigurationResult{}, err
		case <-time.After(pause):
		}
	}
}

// fetchOnce is one attempt; retry says whether another may help.
func (c *AgentConfigurationClient) fetchOnce(ctx context.Context, limit time.Duration) (_ AgentConfigurationResult, retry bool, _ error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	u := strings.TrimRight(c.URL, "/") + "/projects/api/agent-configuration/document"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return AgentConfigurationResult{}, false, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.client().Do(req)
	if err != nil {
		return AgentConfigurationResult{}, true, fmt.Errorf("qits-projects agent configuration could not be fetched: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if res.StatusCode >= 400 {
		retry := res.StatusCode == 401 || res.StatusCode == 403 || res.StatusCode >= 500
		return AgentConfigurationResult{}, retry, fmt.Errorf("qits-projects agent configuration answered %d: %s", res.StatusCode, firstLine(raw))
	}
	if res.StatusCode != http.StatusOK {
		return AgentConfigurationResult{}, false, fmt.Errorf("qits-projects agent configuration answered %d", res.StatusCode)
	}
	if err != nil {
		return AgentConfigurationResult{}, true, fmt.Errorf("qits-projects agent configuration could not be read: %w", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return AgentConfigurationResult{}, false, fmt.Errorf("qits-projects agent configuration returned an empty body")
	}
	var doc AgentConfigurationDocument
	if json.Unmarshal(trimmed, &doc) != nil {
		// The decoder's error may quote a value.
		return AgentConfigurationResult{}, false, errUnreadableConfiguration
	}
	return AgentConfigurationResult{Raw: string(trimmed), Document: doc}, false, nil
}

var errUnreadableConfiguration = errors.New("qits-projects agent configuration is not a readable document")
