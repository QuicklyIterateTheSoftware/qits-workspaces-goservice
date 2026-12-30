// Package lifecycletest holds the fakes the lifecycle's tests run against:
// an httptest qits-system speaking the lease API, and in-memory qits-idp
// tokens, qits-projects repositories, daemon registry and agent machinery.
package lifecycletest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/live"
	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/docker"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// QueuedDetail is the detail the fake gives a new lease.
const QueuedDetail = "no target has a free WORKSPACE slot"

// End is one end of a lease the fake was asked for.
type End struct{ ID, Reason string }

// Refusal is an answer the fake gives instead of the next create.
type Refusal struct {
	Status        int
	Code, Message string
}

// System is a fake qits-system: the lease, work-volume and target APIs.
type System struct {
	URL string

	mu sync.Mutex
	// Leases are every lease, in creation order.
	Leases  []*leases.Lease
	Created []leases.CreateLease
	Ends    []End
	Purged  []string
	Refresh []string
	Targets []leases.Target
	// Capacity is what GET /system/api/targets/capacity answers: none of any target by default.
	Capacity leases.Capacity
	// RefuseCapacity answers 503 to a read of the capacity.
	RefuseCapacity bool
	// RefuseCreate answers the next creates; nil creates.
	RefuseCreate *Refusal
	// PurgeConflict answers 409 to a purge.
	PurgeConflict bool
	// Ending makes an end of a granted lease ENDING for that many reads
	// before it is ENDED; -1 keeps it ENDING.
	Ending int
	reads  map[string]int
	// misroute answers 404 to every read and end of one lease, as a wrong
	// path does; the list still works.
	misroute bool
	// hub is the live stream; nil: this qits-system is too old to have one.
	hub       *live.Hub
	stopLive  context.CancelFunc
	liveQuery string
}

// Misroute makes every read and end of one lease answer a 404 that names no
// lease, while the list still works.
func (s *System) Misroute(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.misroute = on
}

// noLease is qits-system's answer for a lease it does not hold: a message
// and no code.
func noLease(w http.ResponseWriter, id string) {
	answer(w, 404, map[string]string{"message": "No lease " + id})
}

// NewSystem starts a fake qits-system for the test.
func NewSystem(t testing.TB) *System {
	s := &System{reads: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /system/api/live", s.live)
	mux.HandleFunc("POST /system/api/leases", s.create)
	mux.HandleFunc("GET /system/api/leases", s.list)
	mux.HandleFunc("GET /system/api/leases/{id}", s.get)
	mux.HandleFunc("DELETE /system/api/leases/{id}", s.end)
	mux.HandleFunc("POST /system/api/leases/{id}/refresh", s.refresh)
	mux.HandleFunc("DELETE /system/api/work-volumes/{key}", s.purge)
	mux.HandleFunc("GET /system/api/targets/capacity", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.RefuseCapacity {
			answer(w, 503, map[string]string{"code": "DOWN", "message": "no database"})
			return
		}
		c := s.Capacity
		c.SlotType = leases.SlotType(r.URL.Query().Get("slotType"))
		if c.Targets == nil {
			c.Targets = []leases.TargetCapacity{}
		}
		answer(w, 200, c)
	})
	mux.HandleFunc("GET /system/api/targets", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		answer(w, 200, append([]leases.Target{}, s.Targets...))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { s.Live(false) })
	s.URL = srv.URL
	return s
}

// Live gives the fake a live stream, which Tell feeds, or takes it away, which ends the open ones.
func (s *System) Live(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopLive != nil {
		s.stopLive()
	}
	s.hub, s.stopLive = nil, nil
	if on {
		ctx, stop := context.WithCancel(context.Background())
		s.hub, s.stopLive = live.NewHub(ctx, live.Options{}), stop
	}
}

// Followers is how many follow the live stream.
func (s *System) Followers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hub == nil {
		return 0
	}
	return s.hub.Open()
}

// LiveQuery is the query of the last request for the live stream.
func (s *System) LiveQuery() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveQuery
}

// Tell sends a lease on the live stream, whatever the fake holds.
func (s *System) Tell(l leases.Lease) {
	s.mu.Lock()
	hub := s.hub
	s.mu.Unlock()
	hub.Publish(live.Frame{Kind: "lease", ID: l.ID, Row: l})
}

func (s *System) live(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	hub := s.hub
	s.liveQuery = r.URL.RawQuery
	s.mu.Unlock()
	if hub == nil {
		http.NotFound(w, r)
		return
	}
	err := hub.Serve(w, r, live.Subscription{Sees: func(live.Frame) bool { return true },
		State: func(context.Context) (out []live.Frame, _ error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, l := range s.Leases {
				if l.State.Live() {
					out = append(out, live.Frame{Kind: "lease", ID: l.ID, Row: *l})
				}
			}
			return out, nil
		}})
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

// DownURL is the origin of a qits-system that is not there: connections are
// refused.
func DownURL(t testing.TB) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return "http://" + addr
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *System) find(id string) *leases.Lease {
	for _, l := range s.Leases {
		if l.ID == id {
			return l
		}
	}
	return nil
}

func (s *System) create(w http.ResponseWriter, r *http.Request) {
	var req leases.CreateLease
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		answer(w, 400, map[string]string{"code": "BAD_REQUEST", "message": err.Error()})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Created = append(s.Created, req)
	if s.RefuseCreate != nil {
		answer(w, s.RefuseCreate.Status, map[string]string{"code": s.RefuseCreate.Code, "message": s.RefuseCreate.Message})
		return
	}
	spec := req.Spec
	l := &leases.Lease{ID: uuid.NewString(), SlotType: req.SlotType, OwnerApp: lifecycle.OwnerApp, OwnerRef: req.OwnerRef,
		ProjectID: req.ProjectID, WorkKey: req.WorkKey, State: leases.StateQueued, Spec: &spec,
		Detail: QueuedDetail, RequestedAt: time.Now().UTC(), Generation: 1}
	s.Leases = append(s.Leases, l)
	answer(w, 201, l)
}

func (s *System) list(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []leases.Lease{}
	for _, l := range s.Leases {
		if l.State != leases.StateEnded {
			out = append(out, *l)
		}
	}
	answer(w, 200, out)
}

func (s *System) get(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.misroute {
		http.NotFound(w, r)
		return
	}
	l := s.find(r.PathValue("id"))
	if l == nil {
		noLease(w, r.PathValue("id"))
		return
	}
	if l.State == leases.StateEnding && s.Ending >= 0 {
		s.reads[l.ID]++
		if s.reads[l.ID] >= s.Ending {
			l.State = leases.StateEnded
		}
	}
	answer(w, 200, *l)
}

func (s *System) end(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := r.PathValue("id")
	if s.misroute {
		http.NotFound(w, r)
		return
	}
	s.Ends = append(s.Ends, End{id, r.URL.Query().Get("reason")})
	l := s.find(id)
	if l == nil {
		noLease(w, id)
		return
	}
	switch {
	case l.State == leases.StateEnded:
	case l.State == leases.StateQueued || s.Ending == 0:
		l.State = leases.StateEnded
	default:
		l.State = leases.StateEnding
	}
	answer(w, 200, *l)
}

func (s *System) refresh(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.find(r.PathValue("id"))
	if l == nil || l.State != leases.StateRunning {
		answer(w, 409, map[string]string{"code": "LEASE_NOT_RUNNING", "message": "the lease is not running"})
		return
	}
	s.Refresh = append(s.Refresh, l.ID)
	l.Generation++
	l.ResolversStale = false
	answer(w, 200, *l)
}

func (s *System) purge(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := r.PathValue("key")
	if s.PurgeConflict {
		answer(w, 409, map[string]string{"code": "WORK_VOLUME_IN_USE", "message": "a live lease uses it"})
		return
	}
	s.Purged = append(s.Purged, key)
	answer(w, 202, leases.WorkVolume{OwnerApp: lifecycle.OwnerApp, WorkKey: key})
}

// Set changes a lease as its target would: its state and more.
func (s *System) Set(id string, state leases.LeaseState, change ...func(*leases.Lease)) leases.Lease {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.find(id)
	if l == nil {
		panic("no lease " + id)
	}
	l.State = state
	for _, c := range change {
		c(l)
	}
	return *l
}

// Lease is one lease as the fake holds it.
func (s *System) Lease(id string) leases.Lease {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.find(id); l != nil {
		return *l
	}
	return leases.Lease{}
}

// Last is the lease created last.
func (s *System) Last() leases.Lease {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.Leases) == 0 {
		return leases.Lease{}
	}
	return *s.Leases[len(s.Leases)-1]
}

// Add puts a lease in the fake that no create made.
func (s *System) Add(l leases.Lease) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Leases = append(s.Leases, &l)
}

// EndsOf are the reasons lease id was ended with.
func (s *System) EndsOf(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, e := range s.Ends {
		if e.ID == id {
			out = append(out, e.Reason)
		}
	}
	return out
}

// Snapshot reads fields under the lock.
func (s *System) Snapshot(fn func(s *System)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// Tokens is a fake qits-idp token API.
type Tokens struct {
	mu      sync.Mutex
	n       int
	Minted  []lifecycle.Token
	Deleted []string
	Held    []lifecycle.TokenView
	// Fail answers the next mints.
	Fail error
	// OnCommission, when set, runs once, while the next mint is under way.
	OnCommission func()
	// Pulls are the registry logins minted, PullsFor the request each was for, PullsDeleted the ids of
	// those deleted since; PullFail answers the next ones.
	Pulls        []lifecycle.Token
	PullsFor     []string
	PullsDeleted []string
	PullFail     error
	// Projects and Workspaces are what each mint claimed.
	Projects, Workspaces []string
}

func (f *Tokens) Commission(_ context.Context, rowID int64, project, workspace string) (lifecycle.Token, error) {
	f.mu.Lock()
	meanwhile := f.OnCommission
	f.OnCommission = nil
	f.mu.Unlock()
	if meanwhile != nil {
		meanwhile()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Fail != nil {
		return lifecycle.Token{}, f.Fail
	}
	f.n++
	t := lifecycle.Token{ID: uuid.NewString(), Value: "qits_tok_" + strconv.Itoa(f.n), Subject: "workspace-" + strconv.FormatInt(rowID, 10)}
	f.Minted = append(f.Minted, t)
	f.Projects = append(f.Projects, project)
	f.Workspaces = append(f.Workspaces, workspace)
	return t, nil
}

func (f *Tokens) CommissionImagePull(_ context.Context, reference string) (lifecycle.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.PullFail != nil {
		return lifecycle.Token{}, f.PullFail
	}
	t := lifecycle.Token{ID: uuid.NewString(), Value: "qits_tok_pull_" + strconv.Itoa(len(f.Pulls)+1), Subject: "image-pull"}
	f.Pulls, f.PullsFor = append(f.Pulls, t), append(f.PullsFor, reference)
	return t, nil
}

// Snapshot reads fields under the lock.
func (f *Tokens) Snapshot(fn func(f *Tokens)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *Tokens) Delete(_ context.Context, id string) {
	if id == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if slices.ContainsFunc(f.Pulls, func(t lifecycle.Token) bool { return t.ID == id }) {
		f.PullsDeleted = append(f.PullsDeleted, id)
		return
	}
	f.Deleted = append(f.Deleted, id)
}

func (f *Tokens) List(context.Context) ([]lifecycle.TokenView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]lifecycle.TokenView(nil), f.Held...), nil
}

// DeletedIDs are the deleted token ids.
func (f *Tokens) DeletedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Deleted...)
}

// Repos is a fake git host, and the qits-projects that knows the projects' UUIDs.
type Repos struct {
	mu   sync.Mutex
	Byid map[string]lifecycle.RepositoryWithProject
	Down bool
	// ProjectsDown: qits-projects alone does not answer, and nothing it said is held.
	ProjectsDown bool
	// Slug is the project's slug that Find says of a repository without one; "" says SlugOf's.
	Slug string
}

func (f *Repos) Find(ctx context.Context, key string) (lifecycle.Repository, bool, error) {
	r, found, err := f.find(key)
	if err == nil && !found {
		return lifecycle.Repository{Gone: !strings.Contains(key, "/")}, false, nil
	}
	if r.ProjectSlug == "" {
		r.ProjectSlug = cmp.Or(f.Slug, SlugOf(r.ProjectID))
	}
	return r.Repository, found, err
}

func (f *Repos) FindWithProject(_ context.Context, key string) (lifecycle.RepositoryWithProject, bool, error) {
	r, found, err := f.find(key)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil && found && f.ProjectsDown {
		return lifecycle.RepositoryWithProject{}, false, errors.New("the project of the repository " + r.Name + " is not known: connection refused")
	}
	return r, found, err
}

func (f *Repos) find(key string) (none lifecycle.RepositoryWithProject, _ bool, _ error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Down {
		return none, false, errors.New("qits-githost could not be asked: connection refused")
	}
	if project, name, named := strings.Cut(key, "/"); named {
		for _, r := range f.Byid {
			if r.Name == name && r.ProjectSlug == project {
				return r, true, nil
			}
		}
		return none, false, nil
	}
	r, ok := f.Byid[key]
	return r, ok, nil
}

// SlugOf is the slug of the project with this UUID, for a repository that Find reads without one, and
// for a caller's token (apitest.Gate).
func SlugOf(projectID string) string {
	switch projectID {
	case "":
		return ""
	case ProjectID:
		return "billing"
	case PlatformProjectID:
		return "qits"
	}
	return "p-" + projectID[max(0, len(projectID)-12):]
}

// Daemons is a fake daemon registry and agent daemon.
type Daemons struct {
	mu           sync.Mutex
	Live         map[int64]lifecycle.DaemonInfo
	Answers      map[string]lifecycle.CleanupAnswer
	WholeAnswers map[string]lifecycle.CleanupAnswer // to a check of the whole workspace; without one that is Answers's
	Dropped      []int64
	OnDrop       func(rowID int64) // when not nil, told of each Drop
}

// Answer sets the answers while the service runs.
func (d *Daemons) Answer(answers map[string]lifecycle.CleanupAnswer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Answers = answers
}

func (d *Daemons) Drop(rowID int64) {
	d.mu.Lock()
	d.Dropped = append(d.Dropped, rowID)
	delete(d.Live, rowID)
	told := d.OnDrop
	d.mu.Unlock()
	if told != nil {
		told(rowID)
	}
}

// DropsOf is how often the row's daemon was dropped.
func (d *Daemons) DropsOf(rowID int64) (n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, id := range d.Dropped {
		if id == rowID {
			n++
		}
	}
	return n
}

func (d *Daemons) Connect(info lifecycle.DaemonInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Live == nil {
		d.Live = map[int64]lifecycle.DaemonInfo{}
	}
	d.Live[info.RowID] = info
}

func (d *Daemons) Disconnect(rowID int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.Live, rowID)
}

func (d *Daemons) Connected(rowID int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.Live[rowID]
	return ok
}

func (d *Daemons) Info(rowID int64) (lifecycle.DaemonInfo, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	i, ok := d.Live[rowID]
	return i, ok
}

func (d *Daemons) All() []lifecycle.DaemonInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []lifecycle.DaemonInfo
	for _, i := range d.Live {
		out = append(out, i)
	}
	return out
}

func (d *Daemons) CleanupCheck(_ context.Context, _ int64, agentID string, whole bool) lifecycle.CleanupAnswer {
	d.mu.Lock()
	defer d.mu.Unlock()
	if a, ok := d.WholeAnswers[agentID]; ok && whole {
		return a
	}
	if a, ok := d.Answers[agentID]; ok {
		return a
	}
	return lifecycle.CleanupAnswer{Found: true, Check: lifecycle.CleanupCheck{Clean: true}}
}

// Agents records what the lifecycle tells the agent machinery.
type Agents struct {
	mu        sync.Mutex
	Kicks     int
	Stopped   []string
	StopAsks  []string
	Delivered map[string][]string
	Logins    int
	Unqueues  []string
	Works     map[uuid.UUID]lifecycle.Work // what Working answers, by agent
}

func (a *Agents) Kick() { a.mu.Lock(); a.Kicks++; a.mu.Unlock() }
func (a *Agents) ContainerStopped(_ context.Context, rowID int64, _, by, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Stopped = append(a.Stopped, strconv.FormatInt(rowID, 10)+" "+by+": "+reason)
}
func (a *Agents) StopAsked(_ context.Context, rowID int64, by string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.StopAsks = append(a.StopAsks, strconv.FormatInt(rowID, 10)+" "+by)
}
func (a *Agents) Deliver(_ context.Context, agentID, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Delivered == nil {
		a.Delivered = map[string][]string{}
	}
	a.Delivered[agentID] = append(a.Delivered[agentID], text)
}
func (a *Agents) LoginsChanged() { a.mu.Lock(); a.Logins++; a.mu.Unlock() }
func (a *Agents) Unqueued(rowID int64, message string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Unqueues = append(a.Unqueues, strconv.FormatInt(rowID, 10)+": "+message)
}

func (a *Agents) Working(agent store.AgentWorktree) lifecycle.Work {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Works[agent.ID]
}

// Read reads fields under the lock.
func (a *Agents) Read(fn func(a *Agents)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(a)
}

// RepoID, ProjectID and Domain are the fixture's repository, project and domain.
const (
	RepoID    = "00000000-0000-4000-8000-000000000013"
	ProjectID = "00000000-0000-4000-8000-00000000000e"
	// PlatformProjectID is the platform's own project, qits, whose desk is the platform's.
	PlatformProjectID = "00000000-0000-4000-8000-0000000000a1"
	Domain            = "example.test"
)

// Env is a lifecycle over the fakes and a fresh database.
type Env struct {
	Service *lifecycle.Service
	System  *System
	Tokens  *Tokens
	Repos   *Repos
	Daemons *Daemons
	Agents  *Agents
	Bus     *testkit.Bus
	Logs    *testkit.LogRecords
	// Nodes is the fake nodes-control, once WithNodes gave the lifecycle one.
	Nodes *NodesControl
	// Reserves are qits-system's targets' reserves WithNodes gave the lifecycle: none at first.
	Reserves *Reserves
}

// WithNodes gives the lifecycle a fake nodes-control, and qits-system's credential volumes: lab's an
// operator's own, nas's left to the default. Without placement nodes, every row still goes to leases.
func (e *Env) WithNodes(t testing.TB) *NodesControl {
	t.Helper()
	e.Nodes = NewNodesControl(t)
	e.Service.Containers = &nodescontrol.Client{BaseURL: e.Nodes.URL, HTTP: &http.Client{Timeout: 10 * time.Second}}
	e.Service.Subject = Subject
	e.Service.CredentialVolumes = Volumes{NodeLabID: "qits_shared_dot_claude"}
	e.Reserves = &Reserves{}
	e.Service.TargetReserves = e.Reserves
	return e.Nodes
}

// FillFromMirror turns the filling of new workspaces on, with a git mirror on each of the nodes given:
// the fixture's repository counts as its project's wrapper.
func (e *Env) FillFromMirror(nodes ...string) {
	e.Service.FillFromMirror = func(context.Context, int64) bool { return true }
	e.Service.FillProjects = func(context.Context) ([]workspacefill.Project, error) {
		return []workspacefill.Project{{ID: PlatformProjectID, Slug: "qits", Wrapper: "qits-qits"}, {ID: ProjectID, Slug: "billing", Wrapper: "invoices"}}, nil
	}
	e.Service.ProjectID = func(_ context.Context, slug string) (string, bool, error) {
		return PlatformProjectID, slug == lifecycle.PlatformProject, nil
	}
	e.Reserves.List = nil
	for _, n := range nodes {
		e.Reserves.List = append(e.Reserves.List, lifecycle.TargetReserve{Name: n, GitMirror: true})
	}
}

// PlaceOn sets the placement nodes.
func (e *Env) PlaceOn(t testing.TB, nodes ...string) {
	t.Helper()
	if _, err := e.Service.SetPlacementNodes(context.Background(), nodes, "test"); err != nil {
		t.Fatal(err)
	}
}

// Settings are the Java defaults, with short waits for tests.
func Settings() config.Lifecycle {
	return config.Lifecycle{
		Domain: Domain, DaemonHost: "workspaces", ImageVersion: pinned(),
		Timezone: "UTC", DaemonAPIToken: "qits-workspace-daemon", AutoPush: true,
		MemoryLimit: "6g", MemorySwapLimit: "8g", OOMScoreAdj: 600,
		LeaseReconcile: 30 * time.Second, LeaselessGrace: 5 * time.Minute, ResolverRefresh: 5 * time.Minute,
		RefreshSettle: time.Second, RefreshCooldown: 30 * time.Minute, LoginReconcile: 5 * time.Minute,
		CommissionReconcile: time.Hour, ProvisionConnectTimeout: 2 * time.Second, LateDaemonGrace: 5 * time.Minute, AdhocConnectTimeout: 3 * time.Second, AdhocReportGrace: 10 * time.Minute, ProvisionTimeout: 5 * time.Second,
		ContainerMemoryMb: 6144, ProjectContainerMemoryMb: 3072, WorkerContainerMemoryMb: 6144, ContainerReconcile: 10 * time.Second, PrepareTimeout: 5 * time.Second,
		FillMemoryMb: 1024, FillTimeout: 5 * time.Second, DirectorySweep: 10 * time.Minute,
	}
}

// pinned is the workspace image version docker/Dockerfile pins, which
// config.Load hands the lifecycle when no override is set.
func pinned() string {
	v, err := docker.WorkspaceVersion()
	if err != nil {
		panic(err)
	}
	return v
}

// New is a lifecycle over the fakes. systemURL "" starts a fake qits-system.
func New(t testing.TB, systemURL string) *Env {
	t.Helper()
	e := &Env{Tokens: &Tokens{}, Daemons: &Daemons{}, Agents: &Agents{}, Bus: &testkit.Bus{}, Logs: &testkit.LogRecords{},
		Repos: &Repos{Byid: map[string]lifecycle.RepositoryWithProject{
			RepoID: {ID: RepoID, Name: "invoices", ProjectID: ProjectID, MainBranch: "master"}}}}
	if systemURL == "" {
		e.System = NewSystem(t)
		systemURL = e.System.URL
	}
	client, err := leases.New(leases.Options{URL: systemURL, Client: &http.Client{Timeout: 10 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	e.Service = lifecycle.New(&lifecycle.Service{
		Settings: Settings(), DB: testkit.Database(t), Leases: client, SlotCapacity: client,
		TargetNames: &lifecycle.TargetVolumeClient{URL: systemURL, HTTP: &http.Client{Timeout: 10 * time.Second}},
		Tokens:      e.Tokens, Repositories: e.Repos,
		Registry: e.Daemons, AgentDaemons: e.Daemons, Agents: e.Agents, Bus: e.Bus, Log: e.Logs.Logger(log.Handler()),
	})
	ctx, cancel := context.WithCancel(context.Background())
	e.Service.SetBackground(ctx)
	t.Cleanup(func() {
		cancel()
		e.Service.Wait()
	})
	return e
}

// Stops are the workspaces told stopped so far: workspace, by, reason and agents (no event says it).
func (e *Env) Stops() []map[string]any { return e.Logs.With("a workspace was stopped") }

// Names are the names of the events published so far.
func (e *Env) Names() []string {
	var out []string
	for _, ev := range e.Bus.Snapshot() {
		out = append(out, ev.Name)
	}
	return out
}

// Agent puts a live, RUNNING agent of work item entity on row rowID; with a
// command it may hold worktrees there.
func (e *Env) Agent(t testing.TB, id uuid.UUID, rowID int64, entity string, withCommand bool) uuid.UUID {
	t.Helper()
	q := store.New(e.Service.DB)
	workID, branch := uuid.NewString(), "ticket/"+entity
	a, err := q.InsertAgent(context.Background(), store.InsertAgentParams{ID: id, RepositoryID: RepoID,
		WorkID: &workID, EntityID: &entity, WrapperBranch: &branch, Harness: apigen.AgentHarnessClaude.String(),
		CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	a.WorkspaceID, a.RunState = &rowID, apigen.AgentRunStateRunning.String()
	if withCommand {
		cmd := "cmd-1"
		a.CommandID = &cmd
	}
	if _, err := q.UpdateAgent(context.Background(), agentUpdate(a)); err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// ProjectAgent puts a live, RUNNING agent of the project on row rowID, which it may hold worktrees
// in, and answers it with its token's subject.
func (e *Env) ProjectAgent(t testing.TB, rowID int64, name string) (uuid.UUID, string) {
	t.Helper()
	q := store.New(e.Service.DB)
	project, slug, surface, kind := ProjectID, "billing", "project."+name, "named-agent"
	a, err := q.InsertProjectAgent(context.Background(), store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: RepoID,
		ProjectSlug: &slug, AgentName: &name, Surface: &surface, TokenKind: &kind, TokenContext: &project,
		Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateQueued.String(), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	subject, cmd := "tok-"+a.ID.String(), "cmd-"+name
	if _, err := e.Service.DB.Exec(context.Background(), "update agent_worktree set run_state = 'RUNNING', workspace_id = $1, "+
		"command_id = $2, commissioned_token_subject = $3 where id = $4", rowID, cmd, subject, a.ID); err != nil {
		t.Fatal(err)
	}
	return a.ID, subject
}

// Row sets the slot's columns as a fixture needs them: its workspace id and
// every column UpdateWorkspace writes.
func (e *Env) Row(t testing.TB, w store.Workspace) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.Service.DB.Exec(ctx, "update workspace set workspace_id = $1 where id = $2", w.WorkspaceID, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(e.Service.DB).UpdateWorkspace(ctx, w.UpdateParams()); err != nil {
		t.Fatal(err)
	}
}

func agentUpdate(a store.AgentWorktree) store.UpdateAgentParams {
	return store.UpdateAgentParams{
		ID: a.ID, WorkspaceID: a.WorkspaceID, WorkID: a.WorkID,
		EntityID: a.EntityID, TicketID: a.TicketID, EpicID: a.EpicID, WrapperBranch: a.WrapperBranch,
		Harness: a.Harness, State: a.State, RunState: a.RunState, SessionID: a.SessionID,
		CommandID: a.CommandID, EntityTitle: a.EntityTitle, EntityStatus: a.EntityStatus,
		EntityBlocked: a.EntityBlocked, BlockSource: a.BlockSource, BlockAuthor: a.BlockAuthor,
		PendingText: a.PendingText, PendingCompact: a.PendingCompact, SaidID: a.SaidID, SaidText: a.SaidText,
		SaidAt: a.SaidAt, SaidFirstAt: a.SaidFirstAt, SaidTries: a.SaidTries,
		CommissionedTokenID: a.CommissionedTokenID, CommissionedTokenSubject: a.CommissionedTokenSubject,
		CommissionedToken: a.CommissionedToken, GitRefs: a.GitRefs, WaitingSince: a.WaitingSince,
		LastActivityAt: a.LastActivityAt, CleanupPromptedAt: a.CleanupPromptedAt,
		ObsoleteAt: a.ObsoleteAt, BranchConsumedAt: a.BranchConsumedAt,
		ConsumedVersion: a.ConsumedVersion, ConsumedCommit: a.ConsumedCommit,
		StartRefusal: a.StartRefusal, StartRefusedAt: a.StartRefusedAt,
		StartedWorkspaceID: a.StartedWorkspaceID, NudgedAt: a.NudgedAt, NudgeCount: a.NudgeCount,
		BlockedAt: a.BlockedAt, DeskAskedAt: a.DeskAskedAt, AttentionCode: a.AttentionCode,
		AttentionReason: a.AttentionReason, AttentionSince: a.AttentionSince,
		AttentionWaitID: a.AttentionWaitID, PlacedAt: a.PlacedAt, StartedAt: a.StartedAt,
		QueuedAt: a.QueuedAt, ProvisionFailures: a.ProvisionFailures,
		ProvisionFailureCause: a.ProvisionFailureCause, ProvisionFailureSlots: a.ProvisionFailureSlots,
		RemovedAt: a.RemovedAt,
	}
}
