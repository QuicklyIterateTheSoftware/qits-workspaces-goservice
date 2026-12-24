package server_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

type workspace struct {
	RuntimeStatus     string     `json:"runtimeStatus"`
	DaemonConnectedAt *time.Time `json:"daemonConnectedAt"`
	DaemonVersion     *string    `json:"daemonVersion"`
	LeaseID           *string    `json:"leaseId"`
}

// The whole start of a workspace on a target, through the real routes, the real control socket
// and the lifecycle: ensure-container asks qits-system for a lease; the lease runs; the daemon
// dials home and provisions; the row is RUNNING and WorkspaceStarted is published. Then the
// daemon goes, and a stop ends the lease.
func TestAWorkspaceStartsOnATarget(t *testing.T) {
	env := lt.New(t, "")
	idp := testkit.NewIdp(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool := env.Service.DB.(*db.Pool)
	d := &app.Deps{Config: config.Config{DaemonAPIToken: config.DefaultDaemonAPIToken}, DB: pool,
		Auth: idp.Validator(), Bus: env.Bus, Log: log, Lifecycle: env.Service}
	d.Daemons = daemonhost.New(pool, d.Config.DaemonAPIToken, log)
	env.Service.UseDaemons(d.Daemons)
	var probes health.Registry
	srv := httptest.NewServer(server.New(d, &probes))
	t.Cleanup(srv.Close)

	person := idp.MintWith(t, map[string]any{"preferred_username": "alice"}, api.Admin)
	call := func(method, path string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+person)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, body
	}
	get := func(id int64) workspace {
		t.Helper()
		code, body := call(http.MethodGet, "/workspaces/api/workspaces/"+strconv.FormatInt(id, 10))
		var out struct{ Workspace workspace }
		if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
			t.Fatalf("get: %d %s", code, body)
		}
		return out.Workspace
	}

	w, err := store.New(pool).InsertSlot(t.Context(), store.InsertSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatInt(w.ID, 10)
	code, body := call(http.MethodPost, "/workspaces/api/workspaces/"+id+"/ensure-container")
	if code != http.StatusOK {
		t.Fatalf("ensure-container: %d %s", code, body)
	}
	var started struct {
		Workspace          workspace
		TechnicalProcessID string
	}
	_ = json.Unmarshal(body, &started)
	if started.Workspace.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() || started.TechnicalProcessID == "" {
		t.Fatalf("ensure-container: %s", body)
	}

	lease := env.System.Last()
	env.System.Set(lease.ID, leases.StateRunning, func(l *leases.Lease) { l.TargetID = uuid.NewString() })
	env.Service.ReconcileLeases(t.Context())
	if got := get(w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
		t.Fatalf("lease running, no daemon yet: %+v", got)
	}

	daemon := &daemontest.Daemon{Base: srv.URL, WorkspaceID: id, Bearer: idp.MintSubject(t, "tok-workspace-"+id, "qits:system")}
	if code := daemon.Connect(t); code != http.StatusSwitchingProtocols {
		t.Fatalf("the daemon dialled home: %d", code)
	}
	if _, ok := daemon.Next(t).(daemonproto.Ack); !ok {
		t.Fatal("no ack")
	}
	provision := daemonproto.ProvisionCorrelationID
	daemon.Send(t, daemonproto.CommandChunk{CorrelationID: &provision, Stream: daemonproto.StreamStdout,
		Text: daemonproto.S("Cloning into '/workspace/invoices'...\nchecked out main\n")})
	daemon.Send(t, daemonproto.Provisioned{WorkspaceID: daemonproto.S("ws-" + id), Head: daemonproto.S("abc123")})

	eventually(t, "RUNNING", func() bool { return get(w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() })
	eventually(t, "WorkspaceStarted", func() bool {
		for _, e := range env.Bus.Snapshot() {
			if e.Name == "WorkspaceStarted" {
				return true
			}
		}
		return false
	})
	if got := get(w.ID); got.DaemonConnectedAt == nil || got.DaemonVersion == nil || *got.DaemonVersion != "2026.1207.54643" {
		t.Fatalf("the daemon's facts: %+v", got)
	}
	p, ok := env.Service.Processes.Find(started.TechnicalProcessID)
	if !ok {
		t.Fatal("no process")
	}
	frames, _ := p.Frames()
	var lines []string
	for _, f := range frames {
		if f.Kind == "line" {
			lines = append(lines, f.Line)
		}
	}
	for _, want := range []string{"Cloning into '/workspace/invoices'...", "checked out main"} {
		if !slices.Contains(lines, want) {
			t.Fatalf("the process lacks %q: %q", want, lines)
		}
	}

	daemon.Close()
	eventually(t, "the daemon gone", func() bool { return get(w.ID).DaemonConnectedAt == nil })
	if got := get(w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		t.Fatalf("a daemon disconnect changed the row: %+v", got)
	}

	code, body = call(http.MethodPost, "/workspaces/api/workspaces/"+id+"/stop-container")
	if code != http.StatusOK || !strings.Contains(string(body), `"runtimeStatus":"STOPPED"`) {
		t.Fatalf("stop-container: %d %s", code, body)
	}
	if ends := env.System.EndsOf(lease.ID); !slices.Equal(ends, []string{"stop-container by alice"}) {
		t.Fatalf("ends: %v", ends)
	}
	stopped := false
	for _, e := range env.Bus.Snapshot() {
		stopped = stopped || e.Name == "WorkspaceStopped"
	}
	if !stopped {
		t.Fatal("no WorkspaceStopped")
	}
}

// Recreate asks the connected daemon, through its tunnel, whether an agent's worktrees hold
// work, and refuses while they do.
func TestRecreateAsksTheDaemon(t *testing.T) {
	env := lt.New(t, "")
	idp := testkit.NewIdp(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool := env.Service.DB.(*db.Pool)
	d := &app.Deps{Config: config.Config{DaemonAPIToken: config.DefaultDaemonAPIToken}, DB: pool,
		Auth: idp.Validator(), Bus: env.Bus, Log: log, Lifecycle: env.Service}
	d.Daemons = daemonhost.New(pool, d.Config.DaemonAPIToken, log)
	env.Service.UseDaemons(d.Daemons)
	var probes health.Registry
	srv := httptest.NewServer(server.New(d, &probes))
	t.Cleanup(srv.Close)

	w, err := store.New(pool).InsertSlot(t.Context(), store.InsertSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String()
	env.Row(t, w)
	agent := env.Agent(t, uuid.New(), w.ID, "contract-00000001-9", true)
	asked := make(chan string, 4)
	daemonAPI := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		asked <- r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization")
		_, _ = io.WriteString(rw, `{"clean":false,"dirty":[],"unpushed":[{"repository":"invoices","branch":"ticket/x","commits":3}]}`)
	})
	id := strconv.FormatInt(w.ID, 10)
	daemon := &daemontest.Daemon{Base: srv.URL, WorkspaceID: id, Bearer: idp.Mint(t, "qits:system"), API: daemonAPI}
	daemon.Connect(t)
	eventually(t, "connected", func() bool { return d.Daemons.Registry.Live(w.ID) })

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/workspaces/api/workspaces/"+id+"/recreate-container", nil)
	req.Header.Set("Authorization", "Bearer "+idp.Mint(t, api.Admin))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "AGENT_HAS_LEFTOVER_WORK") ||
		!strings.Contains(string(body), "3 unpushed commit(s) in invoices on ticket/x") {
		t.Fatalf("recreate: %d %s", res.StatusCode, body)
	}
	want := "GET /workspaces/container/" + id + "/agent-worktrees/" + agent.String() + "/cleanup-check Bearer " + config.DefaultDaemonAPIToken
	if got := <-asked; got != want {
		t.Fatalf("the daemon was asked %q, want %q", got, want)
	}
}
