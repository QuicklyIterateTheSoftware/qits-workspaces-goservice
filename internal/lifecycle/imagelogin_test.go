package lifecycle_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

// withoutImage takes the image off every node: a container starts only with a login that was minted, not
// deleted, and not named as ended by the answer.
func withoutImage(e *lt.Env) (end func()) {
	var mu sync.Mutex
	ended := map[string]bool{}
	takes := func(l nodescontrol.RegistryLogin) (ok bool) {
		mu.Lock()
		defer mu.Unlock()
		e.Tokens.Snapshot(func(f *lt.Tokens) {
			i := slices.IndexFunc(f.Pulls, func(t lifecycle.Token) bool { return t.Value == l.Password })
			ok = i >= 0 && !slices.Contains(f.PullsDeleted, f.Pulls[i].ID) && !ended[l.Password]
		})
		return ok
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.ImageMissing, n.Pulls = true, takes })
	return func() {
		mu.Lock()
		defer mu.Unlock()
		e.Tokens.Snapshot(func(f *lt.Tokens) {
			for _, t := range f.Pulls {
				ended[t.Value] = true
			}
		})
	}
}

// passwords are those of the requests; "" is a request without a login.
func passwords(puts []lt.Put) (out []string) {
	for _, p := range puts {
		word := ""
		if l := p.Request.RegistryLogin; l != nil {
			word = l.Password
		}
		out = append(out, word)
	}
	return out
}

// A workspace starts on a node that never had its image: every request has a login. The preparation and the
// filling share one, so that their pulls are joined; the workspace has its own, and so has each later start.
func TestEachRequestHasARegistryLogin(t *testing.T) {
	e := filled(t, lt.NodeLab)
	end := withoutImage(e)
	w := startedOnNodes(t, e)
	first := slices.Concat(passwords(e.Nodes.PreparePuts()), passwords(e.Nodes.FillPuts()), passwords(e.Nodes.WorkspacePuts()))
	if len(first) != 3 || slices.Contains(first, "") || first[0] != first[1] || first[1] == first[2] {
		t.Fatalf("the logins are %q", first)
	}
	e.Tokens.Snapshot(func(f *lt.Tokens) {
		ref := "ws-" + lt.Itoa(w.ID)
		if !slices.Equal(f.PullsFor, []string{ref + " preparation", ref}) {
			t.Fatalf("minted for %q", f.PullsFor)
		}
		// The workspace's stays until it ends: its node may pull still.
		if !slices.Equal(f.PullsDeleted, []string{f.Pulls[0].ID}) {
			t.Fatalf("deleted %v of %d", f.PullsDeleted, len(f.Pulls))
		}
	})

	end()
	if err := e.Service.Stop(ctx, w.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
	end()
	recreate(t, e, w.ID)
	e.Nodes.Forget(w.ContainerID.String()) // its node has ended it
	e.Service.StartWaiting(ctx)
	eventually(t, "the recreated container", func() bool { return len(e.Nodes.WorkspacePuts()) == 3 })
	all := passwords(e.Nodes.WorkspacePuts())
	if all[0] == all[1] || all[1] == all[2] || slices.Contains(all, "") {
		t.Fatalf("the workspace's logins are %q", all)
	}
	eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
}

// The containers that clean ended directories up need the image too.
func TestTheCleaningHasARegistryLogin(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	if err := e.Service.GiveUpPlacement(ctx, w.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.Service.SweepDirectories(ctx)
	if got := passwords(e.Nodes.CleanPuts()); len(got) != 1 || got[0] == "" {
		t.Fatalf("the logins are %q", got)
	}
}

// Without a login a start goes on, as its node may have the image.
func TestAStartGoesOnWithoutARegistryLogin(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	log := jsonLog(e)
	e.Tokens.PullFail = errors.New("qits-idp answered 503")
	startedOnNodes(t, e)
	if got := slices.Concat(passwords(e.Nodes.PreparePuts()), passwords(e.Nodes.WorkspacePuts())); !slices.Equal(got, []string{"", ""}) {
		t.Fatalf("the logins are %q", got)
	}
	if n := strings.Count(log.String(), `"level":"WARN","msg":"no registry login could be had`); n != 2 {
		t.Fatalf("%d warnings in %s", n, log)
	}
}

// nodes-control starts a gone container by its old request, whose login has ended. Without the image that
// fails, and a new request follows by itself, for the same container and so with the same volume.
func TestAContainerWhoseRegistryLoginEndedIsRequestedAnew(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	id := w.ContainerID.String()
	withoutImage(e)()
	gone := func() {
		e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
		e.Service.ReconcileContainers(ctx) // starts it
		e.Service.ReconcileContainers(ctx) // reads that it failed
	}
	lifecycle.SetClock(e.Service, func() time.Time { return time.Now().Add(31 * time.Minute) })
	gone()
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt == nil || !strings.Contains(str(got.RuntimeError), "login of the container had ended") {
		t.Fatalf("it does not wait for a new start: %s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
	e.Service.StartWaiting(ctx)
	eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	puts := e.Nodes.WorkspacePuts()
	if words := passwords(puts); len(puts) != 2 || puts[1].ID != id || words[1] == "" || words[0] == words[1] {
		t.Fatalf("the requests are for %v with %q", puts, words)
	}

	// A login that has not ended is not why: that is a failure, and nothing tries for ever.
	lifecycle.SetClock(e.Service, time.Now)
	withoutImage(e)()
	why := "the image could not be pulled: unauthorized"
	e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State, c.Problem = nodescontrol.StateFailed, &why })
	e.Service.ReconcileContainers(ctx)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
}

// The login that both share stays until the later one has ended, whichever that is.
func TestTheSharedLoginStaysWhileOneStillPulls(t *testing.T) {
	for name, slow := range map[string]func(n *lt.NodesControl){
		"the preparation": func(n *lt.NodesControl) { n.PullsFor = 100 },
		"the filling":     func(n *lt.NodesControl) { n.FillPullsFor = 100 },
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			slow(e.Nodes)
			w := slot(t, e)
			started := make(chan error, 1)
			go func() { _, err := e.Service.Start(ctx, w.ID); started <- err }()
			eventually(t, "one of both has ended", func() bool {
				ended := 0
				e.Nodes.Snapshot(func(n *lt.NodesControl) { ended = len(n.GiveUps) })
				return ended == 1
			})
			e.Tokens.Snapshot(func(f *lt.Tokens) {
				if len(f.Pulls) != 1 || len(f.PullsDeleted) != 0 {
					t.Errorf("%d logins, deleted %v", len(f.Pulls), f.PullsDeleted)
				}
			})
			if err := <-started; err != nil {
				t.Fatal(err)
			}
			eventually(t, "the login is deleted", func() (gone bool) {
				e.Tokens.Snapshot(func(f *lt.Tokens) { gone = slices.Contains(f.PullsDeleted, f.Pulls[0].ID) })
				return gone
			})
		})
	}
}

// The time of a preparation and of a filling begins once the node has the image.
func TestAPullDoesNotCountForWhatFollows(t *testing.T) {
	for name, set := range map[string]func(e *lt.Env){
		"the preparation": func(e *lt.Env) { e.Service.Settings.PrepareTimeout, e.Nodes.PullsFor = 300*time.Millisecond, 60 },
		"the filling":     func(e *lt.Env) { e.Service.Settings.FillTimeout, e.Nodes.FillPullsFor = 300*time.Millisecond, 60 },
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			lifecycle.SetPause(e.Service, 10*time.Millisecond)
			set(e)
			w := slot(t, e)
			if _, err := e.Service.Start(ctx, w.ID); err != nil {
				t.Fatal(err)
			}
			isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
		})
	}
}

// jsonLog is the whole log, as the service's own handler writes it.
func jsonLog(e *lt.Env) *logged {
	l := &logged{}
	e.Service.Log = slog.New(slog.NewJSONHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return l
}

// No log, table, event or answer has a login, nor a printed request.
func TestTheRegistryLoginIsNowhere(t *testing.T) {
	e := filled(t, lt.NodeLab)
	log := jsonLog(e)
	withoutImage(e)
	w := startedOnNodes(t, e)
	failing := slot(t, e)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Pulls = func(nodescontrol.RegistryLogin) bool { return false } })
	_, err := e.Service.Start(ctx, failing.ID)
	if err != nil {
		t.Logf("the failing start answers %v", err)
	}
	eventually(t, "a reason", func() bool { return str(row(t, e, failing.ID).RuntimeError) != "" })

	places := map[string]string{"log": log.String(), "error": fmt.Sprint(err)}
	names, qerr := e.Service.DB.Query(ctx, "select table_name::text from information_schema.tables where table_schema = current_schema()")
	if qerr != nil {
		t.Fatal(qerr)
	}
	var tables []string
	for names.Next() {
		var n string
		if err := names.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	names.Close()
	for _, n := range tables {
		var all string
		if err := e.Service.DB.QueryRow(ctx, `select coalesce(string_agg(x::text, ' '), '') from "`+n+`" x`).Scan(&all); err != nil {
			t.Fatal(err)
		}
		places["table "+n] = all
	}
	if !strings.Contains(places["table workspace"], w.ContainerID.String()) {
		t.Fatalf("the tables were not read: %v", tables)
	}
	events, _ := json.Marshal(e.Bus.Snapshot())
	places["events"] = string(events)
	for _, id := range []int64{w.ID, failing.ID} {
		got, err := e.Service.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		answer, _ := json.Marshal(got)
		places["answer "+lt.Itoa(id)] = string(answer)
	}
	login := nodescontrol.RegistryLogin{Username: "token", Password: "qits_tok_pull_x"}
	places["fmt"] = fmt.Sprintf("%v %+v %#v %s %q", login, login, login, &login, login)
	var line bytes.Buffer
	slog.New(slog.NewJSONHandler(&line, nil)).Info("x", "login", login)
	places["slog"] = line.String()
	for where, text := range places {
		if strings.Contains(text, "qits_tok_pull_") {
			t.Errorf("%s has a login: %s", where, text)
		}
	}
}

// The token has a kind without a role at qits-idp, no claim, no Git ref and an end.
func TestTheTokenOfARegistryLogin(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b bytes.Buffer
		_, _ = b.ReadFrom(r.Body)
		body = b.String()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"tokenId":"t","token":"v","subject":"s"}`))
	}))
	defer srv.Close()
	c := &lifecycle.TokenClient{IdpURL: srv.URL + "/idp", HTTP: srv.Client()}
	tok, err := c.CommissionImagePull(ctx, "ws-7 filling")
	if err != nil || tok.Value != "v" || body != `{"contextKind":"image-pull","contextId":"ws-7 filling","gitRefs":[],"expiresIn":1800}` {
		t.Fatalf("%v, asked with %s", err, body)
	}
}

// The commission reconcile deletes a login once it has ended, and not while a node may pull with it.
func TestReapEndedRegistryLogins(t *testing.T) {
	e := lt.New(t, "")
	ended, pulling := time.Now().Add(-31*time.Minute), time.Now().Add(-20*time.Minute)
	e.Tokens.Held = []lifecycle.TokenView{
		{TokenID: "ended", ContextKind: "image-pull", CreatedAt: &ended}, {TokenID: "pulling", ContextKind: "image-pull", CreatedAt: &pulling}}
	if n := e.Service.ReapTokens(ctx); n != 1 || !slices.Equal(e.Tokens.DeletedIDs(), []string{"ended"}) {
		t.Fatalf("reaped %d: %v", n, e.Tokens.DeletedIDs())
	}
}
