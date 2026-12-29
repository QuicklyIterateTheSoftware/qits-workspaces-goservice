package server_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// Every refusal of the daemon sockets and the proxies is one WARN line with its reason, whether
// the role check or the route refused (qits-3342: the live 403s left no line at all). What is
// admitted logs no refusal.
func TestEveryRefusalIsOneWarning(t *testing.T) {
	env := testkit.Start(t)
	ctx := context.Background()
	w, err := store.New(env.Deps.DB).InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "repo-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update workspace set commissioned_token_id = 'token-1',
		commissioned_token_subject = 'tok-workspace-bound' where id = $1`, w.ID); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprint(w.ID)
	agentToken := env.Idp.MintSubject(t, "tok-workspace-other", "qits:agent")
	socket := func(path, bearer string) int {
		h := http.Header{}
		if bearer != "" {
			h.Set("Authorization", "Bearer "+bearer)
		}
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ws, res, err := websocket.Dial(c, "ws"+strings.TrimPrefix(env.URL, "http")+path, &websocket.DialOptions{HTTPHeader: h})
		if err != nil {
			if res == nil {
				t.Fatal(err)
			}
			return res.StatusCode
		}
		ws.CloseNow()
		return http.StatusSwitchingProtocols
	}
	get := func(path, bearer string) int {
		req, _ := http.NewRequest(http.MethodGet, env.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	cases := []struct {
		name   string
		call   func() int
		status int
		level  string
		reason string
	}{
		{"control socket, no bearer", func() int { return socket("/workspaces/daemon/"+id, "") },
			401, "WARN", "refused: bearer token required"},
		{"control socket, a ci run", func() int { return socket("/workspaces/daemon/"+id, env.Idp.Mint(t, "qits:ci-run")) },
			403, "WARN", "refused: the token's roles do not allow this"},
		{"control socket, another agent", func() int { return socket("/workspaces/daemon/"+id, agentToken) },
			403, "WARN", "refused: the control socket: the agent is not the identity bound to the workspace"},
		{"tunnel, an unknown nonce", func() int { return socket(daemonhost.StreamPathPrefix+"unknown", "") },
			404, "INFO", "refused: the daemon tunnel: an unknown or used nonce"},
		{"tunnel, an invalid bearer", func() int { return socket(daemonhost.StreamPathPrefix+"unknown", "not-a-jwt") },
			401, "WARN", "refused: invalid bearer token"},
		{"container proxy, memory files", func() int {
			return get(daemonhost.ContainerBase(w.ID)+"memory-files/notes.md", env.Idp.Mint(t, "qits:system"))
		}, 403, "INFO", "refused: the workspace proxy: The memory files of a project are not served here."},
		{"container proxy, another agent", func() int { return get(daemonhost.ContainerBase(w.ID)+"x", agentToken) },
			403, "WARN", "refused: the workspace proxy: Not permitted to reach this workspace."},
		{"agent proxy, a ci run", func() int {
			return get("/workspaces/agent/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b/files", env.Idp.Mint(t, "qits:ci-run"))
		}, 403, "WARN", "refused: the token's roles do not allow this"},
		{"control socket, its own agent", func() int {
			return socket("/workspaces/daemon/"+id, env.Idp.MintSubject(t, "tok-workspace-bound", "qits:agent"))
		}, 101, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env.Logs.Take()
			if got := c.call(); got != c.status {
				t.Fatalf("%d, want %d", got, c.status)
			}
			// The socket's handler may still be logging after the client saw the answer.
			time.Sleep(50 * time.Millisecond)
			var refusals []string
			for _, line := range env.Logs.Take() {
				if strings.Contains(line, "refused") {
					refusals = append(refusals, line)
				}
			}
			if c.reason == "" {
				if len(refusals) != 0 {
					t.Fatalf("an admitted call logged %q", refusals)
				}
				return
			}
			wantLevel := "level=" + c.level
			if len(refusals) != 1 || !strings.Contains(refusals[0], wantLevel) ||
				!strings.Contains(refusals[0], c.reason) || !strings.Contains(refusals[0], fmt.Sprintf("status=%d", c.status)) {
				t.Fatalf("logged %q, want one %s %q", refusals, c.level, c.reason)
			}
		})
	}
}
