package lifecycle

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// CommissionAgent mints an agent's own token (qits-3344): kind workspace,
// agent-<id> as its context, its project and its id as claims, and the Git
// refs it may push. qits-idp refusing the refs (400) is answered once more
// with none, so the agent still gets a token: it then pushes nothing, and
// the refusal is logged as an ERROR.
func (c *TokenClient) CommissionAgent(ctx context.Context, agentID, projectID string, gitRefs []string) (Token, error) {
	tok, err := c.CommissionAgentWith(ctx, agentID, projectID, gitRefs)
	if err != nil && len(gitRefs) > 0 && strings.Contains(err.Error(), "answered 400") {
		c.log().Error("qits-idp refused an agent's Git refs; its token is minted without any, so it cannot push",
			"agent", agentID, "gitRefs", gitRefs, "error", err)
		return c.CommissionAgentWith(ctx, agentID, projectID, []string{})
	}
	return tok, err
}

// CommissionAgentWith is CommissionAgent with exactly these refs: a refusal
// of them is the answer.
func (c *TokenClient) CommissionAgentWith(ctx context.Context, agentID, projectID string, gitRefs []string) (Token, error) {
	claims := map[string]string{"agent": agentID}
	if projectID != "" {
		claims["project"] = projectID
	}
	if gitRefs == nil {
		gitRefs = []string{}
	}
	return c.commissionPatiently(ctx, commissionBody{ContextKind: "workspace", ContextID: "agent-" + agentID, Claims: claims, GitRefs: gitRefs})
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
