package lifecycle_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The agent configuration cannot be fetched (qits-5154).

const away = "qits-projects agent configuration answered 503: away"

const agentConfigEnv = "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION"

// fetching is a client of a server that answers each attempt n (from 1) by answer.
func fetching(t *testing.T, answer func(n int32, w http.ResponseWriter, r *http.Request)) (*lifecycle.AgentConfigurationClient, *atomic.Int32) {
	t.Helper()
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { answer(asked.Add(1), w, r) }))
	t.Cleanup(srv.Close)
	return &lifecycle.AgentConfigurationClient{URL: srv.URL, HTTP: srv.Client(),
		Patience: 5 * time.Second, Pause: 10 * time.Millisecond}, &asked
}

func TestAFetchIsTriedAgain(t *testing.T) {
	for _, status := range []int{401, 403, 500, 503} {
		c, asked := fetching(t, func(n int32, w http.ResponseWriter, _ *http.Request) {
			if n == 1 {
				w.WriteHeader(status)
				return
			}
			_, _ = w.Write([]byte(agentConfig))
		})
		if res, err := c.Fetch(ctx); err != nil || res.Raw != agentConfig || asked.Load() != 2 {
			t.Errorf("%d: %v after %d attempts", status, err, asked.Load())
		}
	}
	// A connection cut in the middle of the document is no answer either.
	c, asked := fetching(t, func(n int32, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte(agentConfig[:20]))
			return
		}
		_, _ = w.Write([]byte(agentConfig))
	})
	if _, err := c.Fetch(ctx); err != nil || asked.Load() != 2 {
		t.Errorf("cut: %v after %d attempts", err, asked.Load())
	}
}

func TestAFetchEndsWithinItsPatience(t *testing.T) {
	c, asked := fetching(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "away\nsecond line", http.StatusInternalServerError)
	})
	c.Patience = 300 * time.Millisecond
	begun := time.Now()
	_, err := c.Fetch(ctx)
	if err == nil || err.Error() != "qits-projects agent configuration answered 500: away" || asked.Load() < 2 {
		t.Fatalf("%v after %d attempts", err, asked.Load())
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Fatalf("took %s", took)
	}
}

// The last attempt, cut by the patience, does not hide what qits-projects answered before.
func TestACutFetchSaysWhatTheOneBeforeMet(t *testing.T) {
	c, asked := fetching(t, func(n int32, w http.ResponseWriter, r *http.Request) {
		if n > 1 {
			<-r.Context().Done()
			return
		}
		http.Error(w, "away", http.StatusInternalServerError)
	})
	c.Patience = 500 * time.Millisecond
	if _, err := c.Fetch(ctx); err == nil || err.Error() != "qits-projects agent configuration answered 500: away" || asked.Load() != 2 {
		t.Fatalf("%v after %d attempts", err, asked.Load())
	}
}

func TestAFetchThatCannotHelpIsNotTriedAgain(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
	}{"404": {404, "nothing here"}, "409": {409, ""}, "204": {204, ""}, "206": {206, `{"k":"secret"}`}, "empty": {200, " "},
		"no document": {200, `"secret"`}, "a number": {200, `{"version":2,"surfaces":31337}`}, "no JSON": {200, "secret"}} {
		client, asked := fetching(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		})
		_, err := client.Fetch(ctx)
		if err == nil || asked.Load() != 1 {
			t.Errorf("%s: %v after %d attempts", name, err, asked.Load())
		} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "31337") {
			t.Errorf("%s: quotes the document: %v", name, err)
		}
	}
}

// Each attempt has its own limit, the last one also the patience's.
func TestAHangingFetchIsCut(t *testing.T) {
	hang := func(r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}
	c, asked := fetching(t, func(n int32, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			hang(r)
			return
		}
		_, _ = w.Write([]byte(agentConfig))
	})
	c.Attempt = 100 * time.Millisecond
	if _, err := c.Fetch(ctx); err != nil || asked.Load() != 2 {
		t.Fatalf("%v after %d attempts", err, asked.Load())
	}

	c, _ = fetching(t, func(_ int32, _ http.ResponseWriter, r *http.Request) { hang(r) })
	c.Patience = 200 * time.Millisecond // shorter than an attempt
	begun := time.Now()
	if _, err := c.Fetch(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(begun) > 2*time.Second {
		t.Fatalf("%v after %s", err, time.Since(begun))
	}
}

func TestACancelledFetchStopsAtOnce(t *testing.T) {
	c, asked := fetching(t, func(_ int32, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) })
	c.Patience, c.Pause = time.Minute, 20*time.Second
	ctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(100*time.Millisecond, cancel)
	begun := time.Now()
	if _, err := c.Fetch(ctx); err == nil || time.Since(begun) > 5*time.Second || asked.Load() != 1 {
		t.Fatalf("%v after %s and %d attempts", err, time.Since(begun), asked.Load())
	}
}

// The reason goes into a text column, which takes no broken UTF-8 and no NUL.
func TestARefusalIsTextWhateverItHolds(t *testing.T) {
	c, _ := fetching(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(404)
		_, _ = w.Write([]byte("a\x00b" + strings.Repeat("ü", 200)))
	})
	if _, err := c.Fetch(ctx); err == nil || !utf8.ValidString(err.Error()) || strings.Contains(err.Error(), "\x00") {
		t.Fatalf("%q", err)
	}
}

// run brings the row up: RUNNING.
func run(t *testing.T, e *lt.Env, id int64) {
	t.Helper()
	if w := row(t, e, id); w.Adhoc {
		mustClaim(t, e, w.LeaseID.String())
		mustReport(t, e, w.LeaseID.String(), "RUNNING", "RUNNING")
	} else {
		eventually(t, "PROVISIONING", func() bool { return status(t, e, id) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	}
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: id, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(id, daemonVersion)
	e.Service.Provisioned(id, true, "")
	eventually(t, "RUNNING", func() bool { return row(t, e, id).RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() })
}

func TestAWorkspaceStartsWithoutItsConfigurationAndSaysSo(t *testing.T) {
	for name, create := range map[string]func(*lt.Env) (store.Workspace, error){
		"work":     func(e *lt.Env) (store.Workspace, error) { return e.Service.CreateSlot(ctx, lt.RepoID) },
		"standing": func(e *lt.Env) (store.Workspace, error) { return e.Service.CreateStandingSlot(ctx, lt.RepoID) },
		"adhoc": func(e *lt.Env) (store.Workspace, error) {
			w, err := e.Service.CreateAdhocSlot(ctx, lt.RepoID, leader, false)
			if err == nil {
				_, err = e.Service.StartAdhoc(ctx, w.ID)
			}
			return w, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			var hints atomic.Int32
			e.Service.OnChange = func(string, int64) { hints.Add(1) }
			e.Service.AgentConfigurations = configs{err: errors.New(away)}
			w, err := create(e)
			if err != nil {
				t.Fatal(err)
			}
			got := row(t, e, w.ID)
			if name == "adhoc" {
				if str(got.AgentConfigurationError) != away || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() || got.LeaseID == nil {
					t.Fatalf("started: %+v", got)
				}
			} else {
				if str(got.AgentConfigurationError) != away || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || got.ContainerID == nil {
					t.Fatalf("started: %+v", got)
				}
			}
			env := func(start int) map[string]string {
				if name == "adhoc" {
					return leaseSpec(t, e, row(t, e, w.ID).LeaseID.String()).Env
				}
				return e.Nodes.WorkspacePuts()[start].Request.Secrets
			}
			if _, ok := env(0)[agentConfigEnv]; ok || hints.Load() == 0 {
				t.Fatalf("document %v, %d hints", ok, hints.Load())
			}
			run(t, e, w.ID)
			if got := row(t, e, w.ID); str(got.AgentConfigurationError) != away || got.RuntimeError != nil {
				t.Fatalf("running: %+v", got)
			}
			if view, err := e.Service.Get(ctx, w.ID); err != nil || view.AgentConfigurationError != away {
				t.Fatalf("view: %+v %v", view, err)
			}

			// The next start with the document clears it.
			e.Service.AgentConfigurations = configs{raw: agentConfig}
			if name == "adhoc" {
				err = e.Service.StopAdhoc(ctx, w.ID, "me")
			} else {
				err = e.Service.Stop(ctx, w.ID, "me")
			}
			if err != nil {
				t.Fatal(err)
			}
			if name == "adhoc" {
				mustReport(t, e, row(t, e, w.ID).LeaseID.String(), "ENDED", "ENDED")
				_, err = e.Service.StartAdhoc(ctx, w.ID)
			} else {
				_, err = e.Service.Start(ctx, w.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			got = row(t, e, w.ID)
			if got.AgentConfigurationError != nil || (name == "adhoc" && got.LeaseID == nil) || (name != "adhoc" && got.ContainerID == nil) {
				t.Fatalf("started again: %+v", got)
			}
			if env(1)[agentConfigEnv] == "" {
				t.Fatal("no document in the second start")
			}
			view, err := e.Service.Get(ctx, w.ID)
			raw, _ := json.Marshal(view)
			if err != nil || strings.Contains(string(raw), "agentConfigurationError") {
				t.Fatalf("view: %s %v", raw, err)
			}
		})
	}
}

func TestANarratedStartSaysItHasNoConfiguration(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	e.Service.AgentConfigurations = configs{err: errors.New(away)}
	id, err := e.Service.Start(ctx, slot(t, e).ID)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := e.Service.Processes.Find(id)
	if !ok {
		t.Fatal("no process")
	}
	frames, _ := p.Frames()
	if !slices.ContainsFunc(frames, func(f lifecycle.Frame) bool {
		return strings.Contains(f.Line, "without the agent configuration") && strings.Contains(f.Line, away)
	}) {
		t.Fatalf("frames: %+v", frames)
	}
}

// A start that lost its slot to another says nothing of its own on the row.
func TestAStartWithoutALeaseMarksNothing(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := slot(t, e)
	// Another start gives the row its own token while this one fetches.
	e.Service.AgentConfigurations = fetches(func() (lifecycle.AgentConfigurationResult, error) {
		return lifecycle.AgentConfigurationResult{}, takeOver(t, e, w.ID)
	})
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.AgentConfigurationError != nil || got.Node != nil || str(got.CommissionedTokenID) != "theirs" {
		t.Fatalf("row: %+v", got)
	}
}

type fetches func() (lifecycle.AgentConfigurationResult, error)

func (f fetches) Fetch(context.Context) (lifecycle.AgentConfigurationResult, error) { return f() }

// takeOver gives the row another start's token, and answers a failed fetch.
func takeOver(t *testing.T, e *lt.Env, id int64) error {
	if _, err := e.Service.DB.Exec(ctx, "update workspace set commissioned_token_id = 'theirs' where id = $1", id); err != nil {
		t.Error(err)
	}
	return errors.New(away)
}

func TestAProjectWorkspaceDoesNotStartWithoutItsConfiguration(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	e.Service.AgentConfigurations = configs{err: errors.New(away)}
	w, err := e.Service.CreateProjectSlot(ctx, lt.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(when string, mints int) {
		t.Helper()
		got := row(t, e, w.ID)
		if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || str(got.RuntimeError) != "AGENT_CONFIGURATION_UNAVAILABLE: "+away ||
			got.ContainerID != nil || got.CommissionedTokenID != nil || got.CommissionedToken != nil || got.AgentConfigurationError != nil {
			t.Fatalf("%s: %+v", when, got)
		}
		if n := len(e.Nodes.WorkspacePuts()); n != 0 || len(e.Tokens.Minted) != mints || len(e.Tokens.DeletedIDs()) != mints {
			t.Fatalf("%s: %d containers, minted %v, deleted %v", when, n, e.Tokens.Minted, e.Tokens.DeletedIDs())
		}
	}
	refused("created", 1)
	event(t, e, "WorkspaceFailed")
	id, err := e.Service.Start(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	refused("started again", 2)
	if p, ok := e.Service.Processes.Find(id); !ok {
		t.Fatal("no process")
	} else if done, ok := p.Done(); !done || ok {
		t.Fatalf("the process is done %v, ok %v", done, ok)
	}

	e.Service.AgentConfigurations = configs{raw: agentConfig}
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || got.ContainerID == nil || got.CommissionedToken == nil || got.AgentConfigurationError != nil {
		t.Fatalf("with the configuration: %+v", got)
	}
	if e.Nodes.WorkspacePuts()[0].Request.Secrets[agentConfigEnv] != agentConfig {
		t.Fatal("no document in the start")
	}
}

// The fetch takes a while: a start that another one overtook fails nothing.
func TestAnOvertakenProjectStartFailsNothing(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w, err := q(e).InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	e.Service.AgentConfigurations = fetches(func() (lifecycle.AgentConfigurationResult, error) {
		return lifecycle.AgentConfigurationResult{}, takeOver(t, e, w.ID)
	})
	id, err := e.Service.Start(ctx, w.ID)
	if err != nil || id == "" {
		t.Fatalf("%q %v", id, err)
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil || str(got.CommissionedTokenID) != "theirs" {
		t.Fatalf("row: %+v", got)
	}
	if d := e.Tokens.DeletedIDs(); len(d) != 0 {
		t.Fatalf("deleted %v", d)
	}
}
