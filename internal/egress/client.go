// Package egress is the write-only credential hand-over and non-secret metadata
// client for qits-egress (qits-5829). It reads credential status metadata and
// writes newly obtained harness credentials via mode=replace; it never reads
// stored secrets back and never includes credential bodies in errors or logs.
package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// ClaudeStatus is qits-egress's non-secret ClaudeCredentialStatus response.
type ClaudeStatus struct {
	Held             bool       `json:"held"`
	Usable           bool       `json:"usable"`
	ExpiresAt        *time.Time `json:"expiresAt"`
	RefreshExpiresAt *time.Time `json:"refreshExpiresAt"`
	Scopes           []string   `json:"scopes"`
	SubscriptionType *string    `json:"subscriptionType"`
	RateLimitTier    *string    `json:"rateLimitTier"`
	Source           *string    `json:"source"`
	UpdatedAt        *time.Time `json:"updatedAt"`
	LastRefreshAt    *time.Time `json:"lastRefreshAt"`
	LastRefreshError *string    `json:"lastRefreshError"`
}

// AgyStatus is qits-egress's non-secret AgyCredentialStatus response.
type AgyStatus struct {
	Held             bool       `json:"held"`
	Usable           bool       `json:"usable"`
	ExpiresAt        *time.Time `json:"expiresAt"`
	AuthMethod       *string    `json:"authMethod"`
	IDTokenEmail     *string    `json:"idTokenEmail"`
	Source           *string    `json:"source"`
	UpdatedAt        *time.Time `json:"updatedAt"`
	LastRefreshAt    *time.Time `json:"lastRefreshAt"`
	LastRefreshError *string    `json:"lastRefreshError"`
}

// ClaudeQuotaLimit is one observed Claude usage window reported by qits-egress (qits-6026).
type ClaudeQuotaLimit struct {
	Window      string     `json:"window"`
	UsedPercent float64    `json:"usedPercent"`
	ResetsAt    *time.Time `json:"resetsAt"`
	ObservedAt  time.Time  `json:"observedAt"`
}

// ClaudeQuotaStatus is qits-egress's ClaudeQuotaStatus response.
type ClaudeQuotaStatus struct {
	Limits           []ClaudeQuotaLimit `json:"limits"`
	RateLimitedUntil *time.Time         `json:"rateLimitedUntil"`
	RefreshError     *string            `json:"refreshError"`
}

// Client calls qits-egress's credential status and replace endpoints.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// New constructs a Client targeting base (e.g. https://egress.qits.<domain>)
// using tokens for bearer authentication.
func New(base string, tokens httpx.TokenSource) *Client {
	base = strings.TrimRight(base, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{base}}
	return &Client{BaseURL: base, HTTP: &http.Client{Transport: t, Timeout: 30 * time.Second}}
}

// ClaudeCredential reads non-secret status metadata for the shared Claude login.
func (c *Client) ClaudeCredential(ctx context.Context) (ClaudeStatus, error) {
	var out ClaudeStatus
	err := c.get(ctx, "/egress/api/claude-credential", &out)
	return out, err
}

// AgyCredential reads non-secret status metadata for the shared Antigravity login.
func (c *Client) AgyCredential(ctx context.Context) (AgyStatus, error) {
	var out AgyStatus
	err := c.get(ctx, "/egress/api/agy-credential", &out)
	return out, err
}

// ClaudeQuota reads the latest observed Claude usage limits from qits-egress.
// When refresh is true, qits-egress actively polls Anthropic's OAuth usage endpoint
// using its held login while honoring HTTP 429 backoff (qits-6027).
func (c *Client) ClaudeQuota(ctx context.Context, refresh bool) (ClaudeQuotaStatus, error) {
	var out ClaudeQuotaStatus
	path := "/egress/api/claude-quota"
	if refresh {
		path += "?refresh=true"
	}
	err := c.get(ctx, path, &out)
	return out, err
}

// PutClaudeCredential replaces the shared Claude credential in qits-egress.
// The body is never logged or echoed in errors.
func (c *Client) PutClaudeCredential(ctx context.Context, body json.RawMessage) error {
	return c.putReplace(ctx, "/egress/api/claude-credential?mode=replace", body)
}

// PutAgyCredential replaces the shared Antigravity credential in qits-egress.
// The body is never logged or echoed in errors.
func (c *Client) PutAgyCredential(ctx context.Context, body json.RawMessage) error {
	return c.putReplace(ctx, "/egress/api/agy-credential?mode=replace", body)
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.BaseURL, "/")+path, nil)
	if err != nil {
		return fmt.Errorf("qits-egress request could not be built: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("qits-egress could not be reached: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("qits-egress response could not be read: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("qits-egress %s answered %d", path, res.StatusCode)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("qits-egress %s returned unreadable status", path)
	}
	return nil
}

func (c *Client) putReplace(ctx context.Context, path string, body json.RawMessage) error {
	if len(bytes.TrimSpace(body)) == 0 {
		return fmt.Errorf("empty credential payload")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, strings.TrimRight(c.BaseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("qits-egress credential request could not be built")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := c.httpClient().Do(req)
	if err != nil {
		// Never include underlying transport error details that might quote request/proxy internals.
		return fmt.Errorf("qits-egress credential store could not be reached")
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("qits-egress refused credential replace with status %d", res.StatusCode)
	}
	return nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}
