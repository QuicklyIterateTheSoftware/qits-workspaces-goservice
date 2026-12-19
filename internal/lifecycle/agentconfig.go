package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// AgentConfigurationPath is where the workspace daemon writes the injected
// agent-configuration document at boot.
const AgentConfigurationPath = "/tmp/qits/agent-configuration.json"

// AgentConfigurationDocument matches GET /projects/api/agent-configuration/document
// field-for-field (qits-projects-goservice golden master).
type AgentConfigurationDocument struct {
	Version     int                          `json:"version"`
	GeneratedAt string                       `json:"generatedAt"`
	Surfaces    []AgentSurfaceDocumentEntry  `json:"surfaces"`
}

// AgentSurfaceDocumentEntry pairs a surface configuration with its resolved external MCP servers.
type AgentSurfaceDocumentEntry struct {
	Configuration      AgentSurfaceConfiguration  `json:"configuration"`
	ExternalMcpServers []AgentResolvedMcpServer   `json:"externalMcpServers"`
}

// AgentSurfaceConfiguration is one surface's configuration block.
type AgentSurfaceConfiguration struct {
	Surface            string                  `json:"surface"`
	Harness            string                  `json:"harness"`
	Model              string                  `json:"model"`
	Effort             string                  `json:"effort"`
	RemoteControl      bool                    `json:"remoteControl"`
	PermissionMode     string                  `json:"permissionMode"`
	ActivityTracking   bool                    `json:"activityTracking"`
	SystemPrompt       string                  `json:"systemPrompt"`
	InitialPrompt      string                  `json:"initialPrompt"`
	McpServers         []AgentMcpAttachment    `json:"mcpServers"`
	ExternalMcpServers []AgentMcpCatalogEntry  `json:"externalMcpServers"`
	DisabledPlugins    []string                `json:"disabledPlugins"`
	Shipped            bool                    `json:"shipped"`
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
}

func (c *AgentConfigurationClient) client() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

// Fetch retrieves GET /projects/api/agent-configuration/document.
func (c *AgentConfigurationClient) Fetch(ctx context.Context) (AgentConfigurationResult, error) {
	if strings.TrimSpace(c.URL) == "" {
		return AgentConfigurationResult{}, fmt.Errorf("qits-projects URL is not configured")
	}
	u := strings.TrimRight(c.URL, "/") + "/projects/api/agent-configuration/document"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return AgentConfigurationResult{}, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.client().Do(req)
	if err != nil {
		return AgentConfigurationResult{}, fmt.Errorf("qits-projects agent configuration could not be fetched: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if res.StatusCode != http.StatusOK {
		return AgentConfigurationResult{}, fmt.Errorf("qits-projects agent configuration answered %d: %s", res.StatusCode, firstLine(raw))
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return AgentConfigurationResult{}, fmt.Errorf("qits-projects agent configuration returned an empty body")
	}
	var doc AgentConfigurationDocument
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return AgentConfigurationResult{}, fmt.Errorf("qits-projects agent configuration is not valid JSON: %w", err)
	}
	return AgentConfigurationResult{Raw: string(trimmed), Document: doc}, nil
}
