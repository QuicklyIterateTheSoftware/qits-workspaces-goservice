package lifecycletest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

// The nodes of the fake nodes-control: their target names and ids.
const (
	NodeLab   = "lab"
	NodeNas   = "nas"
	NodeLabID = "983a0438-6e55-468f-b6ce-9b19e26a93d0"
	NodeNasID = "d2616b57-0000-4000-8000-000000000002"
)

// Put is one PUT /nodes/api/containers/{id} the fake was asked.
type Put struct {
	ID      string
	Request nodescontrol.Request
}

// MemoryPut is one PUT /nodes/api/containers/{id}/memory the fake was asked.
type MemoryPut struct {
	ID       string
	MemoryMb int
}

// NodesControl is a fake nodes-control: the container API, the nodes and their resources. A
// preparation container (its reference ends in " preparation") exits at once with PrepareExit; any
// other container runs at once. A container given up stays listed, wanted ended and ending with the
// exit code it had, as long as its node has not removed it: the fake never does (Forget does). It
// takes no put, start or stop any more.
type NodesControl struct {
	URL string

	mu         sync.Mutex
	Nodes      []nodescontrol.Node
	Resources  []nodescontrol.Resources
	containers map[string]*fakeContainer
	order      []string
	// Puts are every request, in order; MemoryPuts are every memory update; Starts, Stops and GiveUps the ids those calls named.
	Puts       []Put
	MemoryPuts []MemoryPut
	Starts     []string
	Stops      []string
	GiveUps    []string
	// LowerWaits, when true, simulates nodes-69 safe lowering: MemoryMb updates to the lower target
	// while MemoryInForce keeps the previous limit and MemoryWaits explains why.
	LowerWaits bool
	// RaiseWaits, when true, simulates async nodes-control raising (qits-6148): MemoryMb updates to the
	// higher target while MemoryInForce keeps its previous value (or nil) until explicitly updated.
	RaiseWaits bool
	// NoSpace answers no-space to a request pinned to one of these nodes, with the MiB it has free.
	NoSpace map[string]int
	// Unfit answers node-unfit to a request pinned to one of these nodes.
	Unfit map[string]bool
	// Away: nodes-control answers nothing but 503.
	Away bool
	// StartNoSpace answers no-space to every start.
	StartNoSpace bool
	// PrepareExit is the exit code of every preparation container; PrepareLog its lines.
	PrepareExit int
	PrepareLog  []string
	// FillExit is the exit code of the filling containers by node, 0 when it names none; Unfillable are
	// the nodes a filling container never runs on, as one without workspacefill.Root; CleanExit is the exit code
	// of the containers that clean ended directories up.
	FillExit map[string]int
	// FillsLong leaves the filling containers running, until a test says that one ended.
	FillsLong  bool
	Unfillable map[string]bool
	CleanExit  int
	// ImageMissing: no node has the image, so a container starts only with a registry login that Pulls takes.
	ImageMissing bool
	Pulls        func(login nodescontrol.RegistryLogin) bool
	// StartsLong leaves the workspace containers starting, until a test says that one runs.
	StartsLong bool
	// PullsFor is how many reads show a preparation container pulling before it ends, FillPullsFor a
	// filling one.
	PullsFor, FillPullsFor int
	// BeforePrepare, when set, runs before a preparation container's request is taken, outside the
	// fake's lock: a test holds starts there until they have all come.
	BeforePrepare func()
	// Shares are the nodes whose percentages apply (allotments.go), by name: there the fake grants memory as nodes-control
	// does, by the containers it holds. TooLarge are the nodes that refuse every request so. AllotmentReads counts the
	// questions for a node's rows.
	Shares         map[string]*Share
	TooLarge       map[string]bool
	AllotmentReads int
	// PullTakes is how long a node needs for an image that it does not have, 0 for none; PullFails is why no node gets one. OnNode are
	// the images that the nodes have or are getting, by node and image, and since when.
	PullTakes time.Duration
	PullFails string
	OnNode    map[string]time.Time
	// Mirrors are each node's mirror state as GET /nodes/api/mirrors answers; MirrorsErr answers 503.
	Mirrors    []nodescontrol.Mirror
	MirrorsErr bool
	// ended are the ids given up.
	ended map[string]bool
}

// Subject is the subject of the token of the service under test.
const Subject = "dev-qits-workspaces-goservice"

// Share is the memory of a node whose percentages apply.
type Share struct {
	// UsableMb is what containers may use there, OthersMb what runs beside them.
	UsableMb, OthersMb int64
	// Percent is what this service may use of it; below 0 it has no row.
	Percent int
	// Off: the percentages were switched off after the nodes were read.
	Off bool
	// FreeOnly: the resources of the node tell the free memory, and not what it is made of.
	FreeOnly bool
}

// memory is what the containers of a node leave, what those of this service take, and the limits of all, without the container id.
func (n *NodesControl) memory(node, id string) (free, used, limits int64) {
	sh := n.Shares[node]
	for _, c := range n.containers {
		busy := !slices.Contains([]string{nodescontrol.StateExited, nodescontrol.StateFailed, nodescontrol.StateGone, nodescontrol.StateStopped}, c.c.State) &&
			(c.c.State != nodescontrol.StateEnding || c.c.ExitCode == nil)
		busy = busy || c.c.StoppedByMaintenance
		if c.c.Node.Target != node || c.c.ID == id || !busy {
			continue
		}
		limits += int64(c.c.MemoryMb)
		if c.c.Consumer == lifecycle.Consumer {
			used += int64(c.c.MemoryMb)
		}
	}
	return max(sh.UsableMb-sh.OthersMb-limits, 0), used, limits
}

func (sh *Share) allottedMb() int64 { return sh.UsableMb * int64(max(sh.Percent, 0)) / 100 }

// refusedByShare answers no-space as nodes-control does where the percentages apply, and says whether it did.
func (n *NodesControl) refusedByShare(w http.ResponseWriter, id, node string, memoryMb int, job bool) bool {
	sh := n.Shares[node]
	if sh == nil {
		return false
	}
	free, used, _ := n.memory(node, id)
	left := max(sh.allottedMb()-used, 0)
	asked := int64(memoryMb)
	switch {
	case sh.Percent < 0 || !job && left < asked:
		problem(w, 409, nodescontrol.CodeNoSpace, fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB for %s. "+
			"Its allotment on the node %s is the reason: %d %%", asked, min(left, free), Subject, node, sh.Percent))
	case free < asked:
		answer(w, 409, map[string]any{"code": nodescontrol.CodeNoSpace, "freeMemoryNeededMb": asked,
			"message": fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB", asked, free)})
	default:
		return false
	}
	return true
}

func (n *NodesControl) allotments(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.AllotmentReads++
	out := []nodescontrol.ServiceMemory{}
	for _, nd := range n.Nodes {
		sh := n.Shares[nd.Target]
		if sh == nil || r.URL.Query().Get("node") != nd.ID {
			continue
		}
		free, used, _ := n.memory(nd.Target, "")
		ref, hundred := nodescontrol.NodeRef{ID: nd.ID, Target: nd.Target}, 100
		out = append(out, nodescontrol.ServiceMemory{Node: ref, Service: "dev-qits-release", Applies: !sh.Off, Percent: &hundred, AllottedMb: &sh.UsableMb, NewPermanentMb: &free})
		if sh.Percent < 0 {
			continue
		}
		allotted := sh.allottedMb()
		now := min(max(allotted-used, 0), free)
		if sh.Off {
			now = free
		}
		most := &now
		if nd.Maintenance != nil {
			most = nil
		}
		out = append(out, nodescontrol.ServiceMemory{Node: ref, Service: Subject, Applies: !sh.Off, Percent: &sh.Percent, AllottedMb: &allotted, UsedMb: used, NewPermanentMb: most})
	}
	answer(w, 200, out)
}

type fakeContainer struct {
	c   nodescontrol.Container
	req nodescontrol.Request
}

// NewNodesControl starts a fake nodes-control with the nodes lab and nas, both with Docker, nas with
// the more memory.
func NewNodesControl(t testing.TB) *NodesControl {
	n := &NodesControl{containers: map[string]*fakeContainer{}, ended: map[string]bool{}, NoSpace: map[string]int{}, Unfit: map[string]bool{},
		OnNode: map[string]time.Time{},
		Shares: map[string]*Share{}, TooLarge: map[string]bool{},
		FillExit: map[string]int{}, Unfillable: map[string]bool{},
		Nodes: []nodescontrol.Node{
			{ID: NodeLabID, Target: NodeLab, Capabilities: nodescontrol.Capabilities{Docker: true}},
			{ID: NodeNasID, Target: NodeNas, Capabilities: nodescontrol.Capabilities{Docker: true}},
		},
		Resources: []nodescontrol.Resources{
			{NodeID: NodeLabID, Target: NodeLab, State: "current", Memory: &nodescontrol.Memory{AvailableBytes: 8 << 30}},
			{NodeID: NodeNasID, Target: NodeNas, State: "current", Memory: &nodescontrol.Memory{AvailableBytes: 16 << 30}},
		}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /nodes/api/nodes", func(w http.ResponseWriter, _ *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		nodes := append([]nodescontrol.Node{}, n.Nodes...)
		for i := range nodes {
			nodes[i].AllotmentsApply = n.Shares[nodes[i].Target] != nil
		}
		answer(w, 200, nodes)
	})
	mux.HandleFunc("GET /nodes/api/resources", func(w http.ResponseWriter, _ *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		list := append([]nodescontrol.Resources{}, n.Resources...)
		for i := range list {
			if n.Shares[list[i].Target] != nil {
				sh := n.Shares[list[i].Target]
				free, _, limits := n.memory(list[i].Target, "")
				m := &nodescontrol.ContainerMemory{FreeBytes: free << 20}
				if !sh.FreeOnly {
					usable, others := sh.UsableMb<<20, sh.OthersMb<<20
					limits <<= 20
					m.UsableBytes, m.LimitsBytes, m.OthersBytes = &usable, &limits, &others
				}
				list[i].ContainerMemory = m
			}
		}
		answer(w, 200, list)
	})
	mux.HandleFunc("GET /nodes/api/mirrors", func(w http.ResponseWriter, _ *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.MirrorsErr {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		out := append([]nodescontrol.Mirror{}, n.Mirrors...)
		if out == nil {
			out = []nodescontrol.Mirror{}
		}
		answer(w, 200, out)
	})
	mux.HandleFunc("GET /nodes/api/allotments", n.allotments)
	mux.HandleFunc("PUT /nodes/api/containers/{id}", n.put)
	mux.HandleFunc("PUT /nodes/api/containers/{id}/memory", n.putMemory)
	mux.HandleFunc("GET /nodes/api/containers", n.list)
	mux.HandleFunc("GET /nodes/api/containers/{id}", func(w http.ResponseWriter, r *http.Request) {
		n.with(w, r, func(c *fakeContainer) {
			seen := c.c
			if n.PullsFor > 0 && strings.HasSuffix(c.req.Reference, " preparation") && !isPulling(c.req) {
				n.PullsFor--
				seen.State, seen.ExitCode = nodescontrol.StatePulling, nil
			}
			if n.FillPullsFor > 0 && isFilling(c.req) {
				n.FillPullsFor--
				seen.State, seen.ExitCode = nodescontrol.StatePulling, nil
			}
			answer(w, 200, n.seen(c, seen))
		})
	})
	mux.HandleFunc("POST /nodes/api/containers/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		n.with(w, r, func(c *fakeContainer) {
			n.Starts = append(n.Starts, c.c.ID)
			if n.refusedEnded(w, c.c.ID) {
				return
			}
			if n.refusedByMaintenance(w, c.c.Node.Target) {
				return
			}
			if n.StartNoSpace {
				problem(w, 409, nodescontrol.CodeNoSpace, "no space available: 6144 MiB were asked for, and the most that a fitting node has free is 512 MiB")
				return
			}
			if n.refusedByShare(w, c.c.ID, c.c.Node.Target, c.c.MemoryMb, c.req.Job) {
				return
			}
			c.c.Generation++
			c.c.Wanted, c.c.State = "running", nodescontrol.StateRunning
			n.pull(c)
			answer(w, 200, c.c)
		})
	})
	mux.HandleFunc("POST /nodes/api/containers/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		n.with(w, r, func(c *fakeContainer) {
			n.Stops = append(n.Stops, c.c.ID)
			if n.refusedEnded(w, c.c.ID) {
				return
			}
			c.c.Wanted, c.c.State, c.c.StoppedByMaintenance = "stopped", nodescontrol.StateStopped, false
			answer(w, 200, c.c)
		})
	})
	mux.HandleFunc("DELETE /nodes/api/containers/{id}", func(w http.ResponseWriter, r *http.Request) {
		n.with(w, r, func(c *fakeContainer) {
			n.GiveUps = append(n.GiveUps, c.c.ID)
			c.c.Wanted, c.c.State, c.c.StoppedByMaintenance = "ended", nodescontrol.StateEnding, false
			n.ended[c.c.ID] = true
			w.WriteHeader(http.StatusAccepted)
		})
	})
	mux.HandleFunc("GET /nodes/api/containers/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		n.with(w, r, func(c *fakeContainer) {
			lines := []nodescontrol.LogLine{}
			for _, l := range n.PrepareLog {
				lines = append(lines, nodescontrol.LogLine{At: time.Now().UTC(), Stream: "stderr", Text: l})
			}
			answer(w, 200, nodescontrol.Logs{Lines: lines})
		})
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		away := n.Away
		n.mu.Unlock()
		if away {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	n.URL = srv.URL
	return n
}

func problem(w http.ResponseWriter, status int, code, message string) {
	answer(w, status, map[string]string{"code": code, "message": message})
}

// refusedEnded answers ended for a container that was given up, and says whether it did.
func (n *NodesControl) refusedEnded(w http.ResponseWriter, id string) bool {
	if n.ended[id] {
		problem(w, 409, nodescontrol.CodeEnded, "the container "+id+" was given up")
	}
	return n.ended[id]
}

// with runs fn on the container the path names under the lock, or answers 404.
func (n *NodesControl) with(w http.ResponseWriter, r *http.Request, fn func(*fakeContainer)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.containers[r.PathValue("id")]
	if !ok {
		problem(w, 404, nodescontrol.CodeUnknownContainer, "no container "+r.PathValue("id"))
		return
	}
	fn(c)
}

func (n *NodesControl) put(w http.ResponseWriter, r *http.Request) {
	var req nodescontrol.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		problem(w, 400, nodescontrol.CodeInvalidRequest, err.Error())
		return
	}
	if strings.HasSuffix(req.Reference, " preparation") && !isPulling(req) && n.BeforePrepare != nil {
		n.BeforePrepare()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	id := r.PathValue("id")
	n.Puts = append(n.Puts, Put{ID: id, Request: req})
	if n.refusedEnded(w, id) {
		return
	}
	node := req.Node
	if n.refusedByMaintenance(w, node) {
		return
	}
	if free, ok := n.NoSpace[node]; ok {
		problem(w, 409, nodescontrol.CodeNoSpace, fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB", req.MemoryMb, free))
		return
	}
	if n.TooLarge[node] && !req.Job {
		problem(w, 409, nodescontrol.CodeTooLarge, "the requests for containers on the node are together larger than its agent reads")
		return
	}
	if n.refusedByShare(w, id, node, req.MemoryMb, req.Job) {
		return
	}
	if n.Unfit[node] {
		problem(w, 409, nodescontrol.CodeNodeUnfit, "the node "+node+" cannot take it: it is away: its agent has not called for a minute")
		return
	}
	nodeID := ""
	for _, nd := range n.Nodes {
		if nd.Target == node {
			nodeID = nd.ID
		}
	}
	if nodeID == "" {
		problem(w, 404, nodescontrol.CodeUnknownNode, "no node "+node)
		return
	}
	state, exit, why := nodescontrol.StateRunning, (*int)(nil), (*string)(nil)
	if n.StartsLong && !isFilling(req) {
		state = nodescontrol.StateStarting
	}
	if code := n.FillExit[node]; isFilling(req) && !n.FillsLong {
		state, exit = nodescontrol.StateExited, &code
		if n.Unfillable[node] {
			gone := "the directory /srv/qits/qits-workspaces/node-work is not there"
			state, exit, why = nodescontrol.StateFailed, nil, &gone
		}
	}
	if isCleaning(req) {
		code := n.CleanExit
		state, exit = nodescontrol.StateExited, &code
	}
	if strings.HasSuffix(req.Reference, " preparation") {
		code := n.PrepareExit
		if isPulling(req) {
			code = 0
		}
		state, exit = nodescontrol.StateExited, &code
	}
	now := time.Now().UTC()
	if c, ok := n.containers[id]; ok {
		// A new login alone is no other request — unless pullFailed is set (nodes-111).
		old, nowReq := c.req, req
		old.RegistryLogin, nowReq.RegistryLogin = nil, nil
		same, _ := json.Marshal(nowReq)
		before, _ := json.Marshal(old)
		wasRunning := c.c.State == nodescontrol.StateRunning || c.c.State == nodescontrol.StateRestarting
		if string(same) != string(before) || c.c.Wanted != "running" || c.c.PullFailed {
			c.c.Generation++
		}
		c.req, c.c.MemoryMb = req, req.MemoryMb
		c.c.Wanted, c.c.RequestedAt = "running", time.Now().UTC()
		if req.KeepOnPullFailure && wasRunning {
			if errWhy := n.pullCheck(c); errWhy != "" {
				c.c.State, c.c.ExitCode, c.c.PullFailed, c.c.Problem = nodescontrol.StateRunning, nil, true, &errWhy
				answer(w, 200, c.c)
				return
			}
			c.c.State, c.c.ExitCode, c.c.Problem, c.c.PullFailed = state, exit, why, false
			answer(w, 200, c.c)
			return
		}
		c.c.State, c.c.ExitCode, c.c.Problem, c.c.PullFailed = state, exit, why, false
		n.pull(c)
		answer(w, 200, c.c)
		return
	}
	ref := req.Reference
	c := &fakeContainer{req: req, c: nodescontrol.Container{ID: id, Consumer: req.Consumer, Reference: &ref,
		Node: nodescontrol.NodeRef{ID: nodeID, Target: node}, MemoryMb: req.MemoryMb, Generation: 1, Wanted: "running",
		State: state, ExitCode: exit, Problem: why, StateSince: now, RequestedAt: now}}
	n.pull(c)
	n.containers[id] = c
	n.order = append(n.order, id)
	answer(w, 201, c.c)
}

func (n *NodesControl) putMemory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MemoryMb int `json:"memoryMb"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		problem(w, 400, nodescontrol.CodeInvalidRequest, err.Error())
		return
	}
	if body.MemoryMb < 16 || body.MemoryMb > 1048576 {
		problem(w, 400, nodescontrol.CodeInvalidRequest, "memoryMb must be 16 to 1048576")
		return
	}
	n.with(w, r, func(c *fakeContainer) {
		n.MemoryPuts = append(n.MemoryPuts, MemoryPut{ID: c.c.ID, MemoryMb: body.MemoryMb})
		if n.refusedEnded(w, c.c.ID) {
			return
		}
		node := c.c.Node.Target
		running := c.c.State == nodescontrol.StateRunning || c.c.State == nodescontrol.StateStarting || c.c.State == nodescontrol.StatePulling || c.c.State == nodescontrol.StateWaiting
		if running && body.MemoryMb > c.c.MemoryMb {
			if free, ok := n.NoSpace[node]; ok {
				problem(w, 409, nodescontrol.CodeNoSpace, fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB", body.MemoryMb, free))
				return
			}
			if n.Unfit[node] {
				problem(w, 409, nodescontrol.CodeNodeUnfit, "the node "+node+" cannot take it: it is away")
				return
			}
			if n.refusedByShare(w, c.c.ID, node, body.MemoryMb, c.req.Job) {
				return
			}
		}
		prevMb := c.c.EffectiveMemoryMb()
		prevDesiredMb := c.c.MemoryMb
		c.c.MemoryMb = body.MemoryMb
		c.req.MemoryMb = body.MemoryMb
		switch {
		case running && body.MemoryMb < prevMb && n.LowerWaits:
			c.c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMb: prevMb, Change: 1}
			c.c.MemoryWaits = &nodescontrol.MemoryWaits{
				CountedMb: prevMb,
				Reason:    fmt.Sprintf("its memory limit goes down to %d MiB once that kills nothing", body.MemoryMb),
			}
		case running && body.MemoryMb > prevDesiredMb && n.RaiseWaits:
			// Keep MemoryInForce at its previous value (including nil) until the node agent reports the resize.
			c.c.MemoryWaits = nil
		default:
			c.c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMb: body.MemoryMb, Change: 2}
			c.c.MemoryWaits = nil
		}
		answer(w, 200, c.c)
	})
}

// pullCheck returns the pull error reason when no node has the image and the pull fails or login is rejected, "" on success.
func (n *NodesControl) pullCheck(c *fakeContainer) string {
	if image := c.c.Node.Target + " " + c.req.Image; n.OnNode[image].IsZero() {
		if n.PullFails != "" {
			return "the image " + c.req.Image + " could not be pulled: " + n.PullFails
		}
		n.OnNode[image] = time.Now().Add(n.PullTakes)
	}
	if !n.ImageMissing || c.req.RegistryLogin != nil && n.Pulls(*c.req.RegistryLogin) {
		return ""
	}
	return "the image " + c.req.Image + " could not be pulled: unauthorized: client credentials required"
}

// pull fails the container when no node has the image and its login does not open the registry.
func (n *NodesControl) pull(c *fakeContainer) {
	if why := n.pullCheck(c); why != "" {
		c.c.State, c.c.ExitCode, c.c.Problem = nodescontrol.StateFailed, nil, &why
	}
}

func (n *NodesControl) list(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := []nodescontrol.Container{}
	for _, id := range n.order {
		c, ok := n.containers[id]
		if !ok {
			continue
		}
		if consumer := r.URL.Query().Get("consumer"); consumer != "" && c.c.Consumer != consumer {
			continue
		}
		out = append(out, n.seen(c, c.c))
	}
	answer(w, 200, out)
}

// seen is the container c as nodes-control shows it: while its node still gets the image, it is pulling.
func (n *NodesControl) seen(c *fakeContainer, as nodescontrol.Container) nodescontrol.Container {
	if at, ok := n.OnNode[c.c.Node.Target+" "+c.req.Image]; ok && time.Now().Before(at) && as.Wanted == "running" {
		as.State, as.ExitCode = nodescontrol.StatePulling, nil
	}
	return as
}

// Maintain begins a maintenance of node, or changes the one that holds; until is nil until somebody ends it. With stop its containers
// stop, as those do that a window which only kept them gets on the way to one that stops them.
func (n *NodesControl) Maintain(node string, until *time.Time, reason string, stop bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	word := map[bool]string{true: "stop", false: "keep"}[stop]
	for i := range n.Nodes {
		if n.Nodes[i].Target == node {
			n.Nodes[i].Maintenance = &nodescontrol.Maintenance{Until: until, Reason: &reason, Containers: word}
		}
	}
	for _, c := range n.containers {
		if stop && c.c.Node.Target == node && c.c.Wanted == "running" && c.c.State != nodescontrol.StateExited {
			c.c.Wanted, c.c.State, c.c.StoppedByMaintenance = "stopped", nodescontrol.StateStopped, true
		}
	}
}

// EndMaintenance ends that of node: what it stopped runs again, as a new generation.
func (n *NodesControl) EndMaintenance(node string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := range n.Nodes {
		if n.Nodes[i].Target == node {
			n.Nodes[i].Maintenance = nil
		}
	}
	for _, c := range n.containers {
		if c.c.StoppedByMaintenance && c.c.Node.Target == node {
			c.c.Generation++
			c.c.Wanted, c.c.State, c.c.StoppedByMaintenance = "running", nodescontrol.StateRunning, false
			n.pull(c)
		}
	}
}

// refusedByMaintenance answers as nodes-control does while node is in maintenance, and says whether it did.
func (n *NodesControl) refusedByMaintenance(w http.ResponseWriter, node string) bool {
	for _, nd := range n.Nodes {
		if m := nd.Maintenance; nd.Target == node && m != nil {
			answer(w, 409, map[string]any{"code": nodescontrol.CodeNoSpace, "message": "no space available: no node takes it now. The node " + node + " is in maintenance",
				"maintenance": []nodescontrol.NodeInMaintenance{{Node: nodescontrol.NodeRef{ID: nd.ID, Target: node}, Until: m.Until, Reason: m.Reason}}})
			return true
		}
	}
	return false
}

// Set changes container id as change says; false when the fake has no such container.
func (n *NodesControl) Set(id string, change func(c *nodescontrol.Container)) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.containers[id]
	if ok {
		change(&c.c)
	}
	return ok
}

// Add puts a container nodes-control holds without this service having asked for it: another
// consumer's, or one of a row's that the fake should show as it is.
func (n *NodesControl) Add(c nodescontrol.Container) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c.Node.ID == "" {
		for _, nd := range n.Nodes {
			if nd.Target == c.Node.Target {
				c.Node.ID = nd.ID
			}
		}
	}
	n.containers[c.ID] = &fakeContainer{c: c}
	n.order = append(n.order, c.ID)
}

// Rename gives a node another name, as its containers say then too.
func (n *NodesControl) Rename(node, name string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := range n.Nodes {
		if n.Nodes[i].Target == node {
			n.Nodes[i].Target = name
		}
	}
	for i := range n.Resources {
		if n.Resources[i].Target == node {
			n.Resources[i].Target = name
		}
	}
	for _, c := range n.containers {
		if c.c.Node.Target == node {
			c.c.Node.Target = name
		}
	}
}

// Forget removes container id as if nodes-control had never heard of it.
func (n *NodesControl) Forget(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.containers, id)
}

// Container is container id as the fake holds it, with its request.
func (n *NodesControl) Container(id string) (nodescontrol.Container, nodescontrol.Request, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.containers[id]
	if !ok {
		return nodescontrol.Container{}, nodescontrol.Request{}, false
	}
	return c.c, c.req, true
}

// GaveUp says whether container id was given up.
func (n *NodesControl) GaveUp(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Contains(n.GiveUps, id)
}

// Snapshot runs fn under the fake's lock.
func (n *NodesControl) Snapshot(fn func(n *NodesControl)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	fn(n)
}

func isFilling(r nodescontrol.Request) bool  { return strings.HasSuffix(r.Reference, " filling") }
func isCleaning(r nodescontrol.Request) bool { return r.Reference == "ended directories" }

// FillPuts and CleanPuts are the requests of the containers that fill a workspace's directory, and of
// those that clean ended ones up.
func (n *NodesControl) FillPuts() []Put  { return n.putsOf(isFilling) }
func (n *NodesControl) CleanPuts() []Put { return n.putsOf(isCleaning) }

func (n *NodesControl) putsOf(is func(nodescontrol.Request) bool) (out []Put) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, p := range n.Puts {
		if is(p.Request) {
			out = append(out, p)
		}
	}
	return out
}

// WorkspacePuts are the requests of workspace containers, without the preparation ones and those that
// work on directories.
func (n *NodesControl) WorkspacePuts() []Put {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []Put
	for _, p := range n.Puts {
		if !strings.HasSuffix(p.Request.Reference, " preparation") && !isFilling(p.Request) && !isCleaning(p.Request) {
			out = append(out, p)
		}
	}
	return out
}

// PreparePuts are the requests of preparation containers.
func (n *NodesControl) PreparePuts() []Put {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []Put
	for _, p := range n.Puts {
		if strings.HasSuffix(p.Request.Reference, " preparation") && !isPulling(p.Request) {
			out = append(out, p)
		}
	}
	return out
}

// PullPuts are the requests of the containers that only bring an image onto a node.
func (n *NodesControl) PullPuts() []Put { return n.putsOf(isPulling) }

func isPulling(r nodescontrol.Request) bool {
	return strings.HasSuffix(r.Reference, " image preparation")
}

// Itoa is strconv.Itoa, for the tests' references.
func Itoa(id int64) string { return strconv.FormatInt(id, 10) }
