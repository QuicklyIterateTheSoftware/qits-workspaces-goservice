package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// claimAgentID names the agent, by its UUID, in the token of every kind of
// agent (qits-5274). It is for display and links only: nobody may decide by
// it. The claim "agent" is another one: services take it for a workspace
// agent, so a standing or project agent's token must not have it.
const claimAgentID = "agent_id"

// CommissionAgent mints an agent's own token (qits-3344): kind workspace, for
// an admin agent workspace-admin, which adds qits:admin-agent (qits-5065),
// agent-<id> as its context, its project and its id (agent, agent_id) as claims, and the Git
// refs it may push. qits-idp refusing the refs (400) is answered once more
// with none, so the agent still gets a token: it then pushes nothing, and
// the refusal is logged as an ERROR. userID is the person who leads the agent,
// "" for none; ErrPersonGone when they were deleted.
func (c *TokenClient) CommissionAgent(ctx context.Context, agentID, projectID string, gitRefs []string, admin bool, userID string) (Token, error) {
	tok, err := c.CommissionAgentWith(ctx, agentID, projectID, gitRefs, admin, userID)
	if err != nil && len(gitRefs) > 0 && strings.Contains(err.Error(), "answered 400") {
		c.log().Error("qits-idp refused an agent's Git refs; its token is minted without any, so it cannot push",
			"agent", agentID, "gitRefs", gitRefs, "error", err)
		return c.CommissionAgentWith(ctx, agentID, projectID, []string{}, admin, userID)
	}
	return tok, err
}

// CommissionAgentWith is CommissionAgent with exactly these refs: a refusal
// of them is the answer.
func (c *TokenClient) CommissionAgentWith(ctx context.Context, agentID, projectID string, gitRefs []string, admin bool, userID string) (Token, error) {
	claims := map[string]string{"agent": agentID, claimAgentID: agentID}
	if projectID != "" {
		claims["project"] = projectID
	}
	if gitRefs == nil {
		gitRefs = []string{}
	}
	kind := "workspace"
	if admin {
		kind = "workspace-admin"
	}
	return c.commissionNamed(ctx, commissionBody{ContextKind: kind, ContextID: "agent-" + agentID, Claims: claims, GitRefs: gitRefs, UserID: userID})
}

// CommissionStandingAgent mints a standing project agent's token (qits-4213):
// contextKind "project-agent", contextId "<projectSlug>-<agentName>",
// claims {"project": "<projectID>", "agent_id": "<agentID>"}, and its current dynamic gitRefs.
func (c *TokenClient) CommissionStandingAgent(ctx context.Context, agentID, projectSlug, projectID, agentName string, gitRefs []string) (Token, error) {
	tok, err := c.CommissionStandingAgentWith(ctx, agentID, projectSlug, projectID, agentName, gitRefs)
	if err != nil && len(gitRefs) > 0 && strings.Contains(err.Error(), "answered 400") {
		c.log().Error("qits-idp refused a standing agent's Git refs; its token is minted without any",
			"project", projectSlug, "agent", agentName, "gitRefs", gitRefs, "error", err)
		return c.CommissionStandingAgentWith(ctx, agentID, projectSlug, projectID, agentName, []string{})
	}
	return tok, err
}

// CommissionStandingAgentWith is CommissionStandingAgent with exactly these refs.
func (c *TokenClient) CommissionStandingAgentWith(ctx context.Context, agentID, projectSlug, projectID, agentName string, gitRefs []string) (Token, error) {
	claims := map[string]string{claimAgentID: agentID}
	if projectID != "" {
		claims["project"] = projectID
	}
	if gitRefs == nil {
		gitRefs = []string{}
	}
	return c.commissionNamed(ctx, commissionBody{
		ContextKind: "project-agent",
		ContextID:   projectSlug + "-" + agentName,
		Claims:      claims,
		GitRefs:     gitRefs,
	})
}

// ProjectTokenKinds are the context kinds a project agent's token may have
// (qits-4851). Its kind decides its roles at qits-idp, which mints any kind
// for any service, so this list is what keeps every other one out.
var ProjectTokenKinds = []string{"desk-delivery", "desk-session", "named-agent", "refinement"}

// CommissionProjectAgent mints a project agent's token as qits-projects did:
// its context, the claims of its project (none for ""), its id (agent_id) and, for a refinement session, of the
// work item it is of. It may push nothing.
func (c *TokenClient) CommissionProjectAgent(ctx context.Context, agentID, kind, contextID, projectID, entityID string) (Token, error) {
	if !slices.Contains(ProjectTokenKinds, kind) {
		return Token{}, fmt.Errorf("%q is no token kind of a project agent", kind)
	}
	claims := map[string]string{claimAgentID: agentID}
	if projectID != "" { // qits-idp refuses a blank claim
		claims["project"] = projectID
	}
	if entityID != "" {
		claims["entity"] = entityID
	}
	return c.commissionNamed(ctx, commissionBody{ContextKind: kind, ContextID: contextID, Claims: claims, GitRefs: []string{}})
}

// SyncTokenGitRefs replaces a token's dynamic gitRefs at qits-idp
// (PUT /idp/api/tokens/{tokenId}/git-refs).
func (c *TokenClient) SyncTokenGitRefs(ctx context.Context, tokenID string, gitRefs []string) error {
	if strings.TrimSpace(tokenID) == "" {
		return nil
	}
	if gitRefs == nil {
		gitRefs = []string{}
	}
	body, _ := json.Marshal(struct {
		GitRefs []string `json:"gitRefs"`
	}{GitRefs: gitRefs})
	u := c.tokensURL(tokenID) + "/git-refs"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(c.ClientID, c.ClientSecret)
	res, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("qits-idp git-refs sync could not be sent: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("qits-idp git-refs sync answered %d: %s", res.StatusCode, firstLine(raw))
	}
	return nil
}

// commissionNamed commissions a token with the claim agent_id. A qits-idp from
// before qits-5274 refuses that claim (400, naming it): the token is asked for
// once more without it, so an agent never lacks a token for want of a name.
func (c *TokenClient) commissionNamed(ctx context.Context, body commissionBody) (Token, error) {
	tok, err := c.commissionPatiently(ctx, body)
	if err == nil || !strings.Contains(err.Error(), "answered 400") || !strings.Contains(err.Error(), claimAgentID) {
		return tok, err
	}
	c.log().Warn("qits-idp refused the claim agent_id; the agent's token is minted without it",
		"agent", body.Claims[claimAgentID], "contextKind", body.ContextKind, "error", err)
	body.Claims = maps.Clone(body.Claims)
	delete(body.Claims, claimAgentID)
	return c.commissionPatiently(ctx, body)
}

func (c *TokenClient) commissionPatiently(ctx context.Context, body commissionBody) (Token, error) {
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
