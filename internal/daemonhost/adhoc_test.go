package daemonhost_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// The daemon on a person's machine gets its workspace's own secret and never the service's.
func TestAnAdhocDaemonIsCalledWithItsOwnSecret(t *testing.T) {
	env := testkit.Start(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.Deps.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	w, err := store.New(env.Deps.DB).InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "repo-1", Leader: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	d := daemon(env, w.ID, env.Idp.Mint(t, "qits:system"))
	d.DialBackBearer = env.Idp.MintSubject(t, "tok-workspace-a", "qits:agent")
	d.API = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte("{}"))
	})
	d.Connect(t)
	d.Next(t)
	ask := func() error {
		_, err := env.Deps.Daemons.Client.Do(ctx, w.ID, daemonhost.Request{Method: "GET", Path: "x"})
		return err
	}
	for name, sql := range map[string]string{
		"no secret and no token": "update workspace set daemon_api_token = null, commissioned_token_id = null, commissioned_token_subject = null where id = $1",
		"no token":               "update workspace set daemon_api_token = 'own', commissioned_token_id = null, commissioned_token_subject = null where id = $1",
		"no secret":              "update workspace set daemon_api_token = null, commissioned_token_id = 't', commissioned_token_subject = 'tok-workspace-a' where id = $1",
		"an abandoned workspace": "update workspace set daemon_api_token = 'own', commissioned_token_id = 't', commissioned_token_subject = 'tok-workspace-a', status = 'ABANDONED' where id = $1",
	} {
		exec(sql, w.ID)
		if err := ask(); !errors.Is(err, daemonhost.ErrNoTunnel) {
			t.Errorf("%s: %v", name, err)
		}
		if env.Deps.Daemons.Tunnels.Pending() != 0 {
			t.Errorf("%s: a stream was asked for", name)
		}
	}
	exec("update workspace set daemon_api_token = 'own', commissioned_token_id = 't', commissioned_token_subject = 'tok-workspace-a', status = 'ACTIVE' where id = $1", w.ID)
	if err := ask(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0] != "Bearer own" {
		t.Fatalf("the daemon saw %q", seen)
	}
}

// A nonce alone opens no stream to it: the dial-back carries the workspace's own token.
func TestAnAdhocDialBackNeedsItsToken(t *testing.T) {
	env := testkit.Start(t)
	id := slot(t, env, "tok-workspace-a")
	if _, err := env.Deps.DB.Exec(context.Background(),
		"update workspace set adhoc = true, leader = 'alice', daemon_api_token = 'own' where id = $1", id); err != nil {
		t.Fatal(err)
	}
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.NoDialBack = true
	d.Connect(t)
	d.Next(t)
	for bearer, want := range map[string]int{"": 404, env.Idp.MintSubject(t, "tok-workspace-b", "qits:agent"): 404,
		env.Idp.MintSubject(t, "tok-workspace-a", "qits:agent"): 101} {
		path, _ := openStream(t, env, id, d)
		if got := dialStream(t, env, path, bearer); got != want {
			t.Errorf("%d, want %d", got, want)
		}
	}
}

// A node-placed ad-hoc workspace (home="nodes", qits-6151) runs on a cluster node with the
// service's daemon API token rather than a per-workspace daemon_api_token, and still binds
// dial-back to its commissioned workspace token (qits-6194).
func TestANodePlacedAdhocDaemonUsesTheServicesSecret(t *testing.T) {
	env := testkit.Start(t)
	ctx := context.Background()
	w, err := store.New(env.Deps.DB).InsertNodeAdhocSlot(ctx, store.InsertNodeAdhocSlotParams{RepositoryID: "repo-1", Leader: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx,
		"update workspace set commissioned_token_id = 't', commissioned_token_subject = 'tok-workspace-node' where id = $1", w.ID); err != nil {
		t.Fatal(err)
	}
	var seen []string
	d := daemon(env, w.ID, env.Idp.MintSubject(t, "tok-workspace-node", "qits:agent"))
	d.DialBackBearer = env.Idp.MintSubject(t, "tok-workspace-node", "qits:agent")
	d.API = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte("{}"))
	})
	d.Connect(t)
	d.Next(t)
	if _, err := env.Deps.Daemons.Client.Do(ctx, w.ID, daemonhost.Request{Method: "GET", Path: "x"}); err != nil {
		t.Fatalf("node-placed ad-hoc call failed: %v", err)
	}
	if len(seen) != 1 || seen[0] != "Bearer "+env.Deps.Config.DaemonAPIToken {
		t.Fatalf("the daemon saw %q, want service token", seen)
	}
	d.Close()
	eventually(t, "disconnected", func() bool { return !env.Deps.Daemons.Registry.Live(w.ID) })

	// Dial-back still requires the workspace's bound token.
	d2 := daemon(env, w.ID, env.Idp.MintSubject(t, "tok-workspace-node", "qits:agent"))
	d2.NoDialBack = true
	d2.Connect(t)
	d2.Next(t)
	for bearer, want := range map[string]int{
		"": 404,
		env.Idp.MintSubject(t, "tok-workspace-other", "qits:agent"): 404,
		env.Idp.MintSubject(t, "tok-workspace-node", "qits:agent"):  101,
	} {
		path, _ := openStream(t, env, w.ID, d2)
		if got := dialStream(t, env, path, bearer); got != want {
			t.Errorf("dial-back %d, want %d", got, want)
		}
	}
}
