package drain

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// rule serves one route: it decides who answers and lets local, the Go handler, or Java do it.
type rule func(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler)

const api = "/workspaces/api"

// rules are every route of internal/api, by pattern. Kinds:
//   - workspace, agent, wait, process, nonce: the owner of the id answers;
//   - lists: the merge of both (Go first when the list is newest first, Java first when it is
//     ordered by id);
//   - created: a new agent, by the toggle unless the work item has a live agent on one side;
//   - toggled: something new that is no agent (a desk's or project agent's wait, a capture);
//   - workItem: the side whose ACTIVE agent works on the item;
//   - branch: the side whose ACTIVE agent owns the branch, else Java;
//   - both: a release consumed a branch, which agents of both may own;
//   - sweep: Java sweeps, keeping the Go agents' branches;
//   - the global event stream is Go's with Java's fanned in.
var rules = map[string]rule{
	// WorkspaceController
	"GET " + api + "/workspaces":                          lists(true),
	"GET " + api + "/workspaces/{id}":                     workspace("id"),
	"GET " + api + "/workspaces/{id}/agents":              workspace("id"),
	"POST " + api + "/workspaces/{id}/ensure-container":   workspace("id"),
	"GET " + api + "/workspaces/{id}/active-process":      workspace("id"),
	"POST " + api + "/workspaces/{id}/stop-container":     workspace("id"),
	"POST " + api + "/workspaces/{id}/delete-container":   workspace("id"),
	"POST " + api + "/workspaces/{id}/recreate-container": workspace("id"),
	"POST " + api + "/workspaces/{id}/discard":            workspace("id"),
	"GET " + api + "/workspaces/{id}/events":              workspace("id"),
	// AgentController
	"GET " + api + "/agents":                                      agentList,
	"GET " + api + "/agents/{id}":                                 agent("id"),
	"POST " + api + "/agents":                                     created,
	"POST " + api + "/agents/{id}/discard":                        agent("id"),
	"POST " + api + "/agents/{id}/prompt":                         agent("id"),
	"POST " + api + "/agents/{id}/interrupt":                      agent("id"),
	"POST " + api + "/agents/{id}/stop":                           agent("id"),
	"POST " + api + "/agents/{id}/restart":                        agent("id"),
	"POST " + api + "/agents/{id}/yield":                          agent("id"),
	"GET " + api + "/agents/{id}/sessions":                        agent("id"),
	"GET " + api + "/agents/{id}/sessions/{sessionId}/transcript": agent("id"),
	"GET " + api + "/agents/{id}/active-process":                  agent("id"),
	// AgentDispatchController
	"POST " + api + "/agent-dispatches":           created,
	"POST " + api + "/agent-dispatches/delivery":  workItem,
	"POST " + api + "/agent-dispatches/blocked":   workItem,
	"POST " + api + "/agent-dispatches/entity":    workItem,
	"GET " + api + "/agent-dispatches/references": lists(false),
	// AgentWaitController
	"POST " + api + "/agents/{agentId}/waits":            agent("agentId"),
	"GET " + api + "/agents/{agentId}/waits":             agent("agentId"),
	"DELETE " + api + "/agents/{agentId}/waits/{waitId}": agent("agentId"),
	// DeskWaitController
	"POST " + api + "/desks/{projectId}/waits":            toggled,
	"GET " + api + "/desks/{projectId}/waits":             lists(false),
	"DELETE " + api + "/desks/{projectId}/waits/{waitId}": wait("waitId"),
	// ProjectAgentWaitController
	"POST " + api + "/project-agent/waits":            toggled,
	"GET " + api + "/project-agent/waits":             lists(false),
	"DELETE " + api + "/project-agent/waits/{waitId}": wait("waitId"),
	// WorkspacePromptDraftController
	"GET " + api + "/agents/{id}/prompt-draft":    agent("id"),
	"PUT " + api + "/agents/{id}/prompt-draft":    agent("id"),
	"DELETE " + api + "/agents/{id}/prompt-draft": agent("id"),
	// WorkspacePromptAttachmentController
	"GET " + api + "/agents/{id}/prompt-attachments":                        agent("id"),
	"POST " + api + "/agents/{id}/prompt-attachments":                       agent("id"),
	"PUT " + api + "/agents/{id}/prompt-attachments/{attachmentId}":         agent("id"),
	"GET " + api + "/agents/{id}/prompt-attachments/{attachmentId}/content": agent("id"),
	"DELETE " + api + "/agents/{id}/prompt-attachments/{attachmentId}":      agent("id"),
	// BranchController, BranchResolutionController, GcController
	"POST " + api + "/branches/merge":      branch("source"),
	"POST " + api + "/branches/cleanup":    branch("branch"),
	"POST " + api + "/branches/resolution": both,
	"POST " + api + "/gc/branches":         sweep,
	// WorkspaceHistoryController
	"GET " + api + "/history":                                            lists(false),
	"GET " + api + "/history/{id}":                                       workspace("id"),
	"GET " + api + "/history/{id}/agent-sessions":                        workspace("id"),
	"GET " + api + "/history/{id}/agent-sessions/{sessionId}/transcript": workspace("id"),
	"PATCH " + api + "/history/{id}":                                     workspace("id"),
	// WorkItemWorkspacesController, PinsController, CaptureResource
	"GET " + api + "/work/workspaces":           lists(false),
	"GET " + api + "/work/{workRef}/workspaces": lists(false),
	"GET " + api + "/pins":                      lists(false),
	"POST " + api + "/capture":                  toggled,
	// The event streams
	"GET " + api + "/events":                          fanIn,
	"GET " + api + "/technical-processes/{id}/events": process,
	// The daemon's sockets and the proxies
	"/workspaces/daemon/{id}":    workspace("id"),
	"/workspaces/daemon/stream/": nonce,
	"/workspaces/container/":     pathWorkspace,
	"/workspaces/agent/":         pathAgent,
}

// serve lets Java answer when java is true, else Go.
func serve(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler, java bool) {
	if java {
		d.forward(w, r)
		return
	}
	local.ServeHTTP(w, r)
}

// javaWorkspace reports whether a workspace id is Java's: a number below GoIDStart. What is no
// number is Go's to refuse.
func javaWorkspace(raw string) bool {
	id, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && id < GoIDStart
}

func workspace(param string) rule {
	return func(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
		serve(d, w, r, local, javaWorkspace(r.PathValue(param)))
	}
}

// javaAgent reports whether an agent id is Java's: a UUID the Go service does not hold.
func (d *Drain) javaAgent(ctx context.Context, raw string) bool {
	id, err := uuid.Parse(raw)
	if err != nil {
		return false
	}
	_, err = d.q.GetAgent(ctx, id)
	return errors.Is(err, pgx.ErrNoRows)
}

func agent(param string) rule {
	return func(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
		serve(d, w, r, local, d.javaAgent(r.Context(), r.PathValue(param)))
	}
}

func wait(param string) rule {
	return func(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
		id, err := uuid.Parse(r.PathValue(param))
		java := false
		if err == nil {
			_, err = d.q.GetWait(r.Context(), id)
			java = errors.Is(err, pgx.ErrNoRows)
		}
		serve(d, w, r, local, java)
	}
}

func process(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	serve(d, w, r, local, !d.processes(r.PathValue("id")))
}

// nonce: a dial-back whose nonce the Go service did not issue is for Java.
func nonce(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	n, _ := strings.CutPrefix(r.URL.Path, "/workspaces/daemon/stream/")
	serve(d, w, r, local, n != "" && !d.nonces(n))
}

// firstSegment is the path segment after prefix.
func firstSegment(r *http.Request, prefix string) string {
	rest, _ := strings.CutPrefix(r.URL.Path, prefix)
	first, _, _ := strings.Cut(rest, "/")
	return first
}

func pathWorkspace(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	serve(d, w, r, local, javaWorkspace(firstSegment(r, "/workspaces/container/")))
}

func pathAgent(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	serve(d, w, r, local, d.javaAgent(r.Context(), firstSegment(r, "/workspaces/agent/")))
}

func lists(javaFirst bool) rule {
	return func(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
		d.merge(w, r, local, javaFirst)
	}
}

// agentList is the agent search: a search in one workspace goes to that workspace's owner; any
// other is the merge, newest first.
func agentList(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	if ws := r.URL.Query().Get("workspaceId"); ws != "" {
		serve(d, w, r, local, javaWorkspace(ws))
		return
	}
	d.merge(w, r, local, false)
}

// toggled: something new goes where the toggle says.
func toggled(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	serve(d, w, r, local, !d.toggleOn(r.Context()))
}

// workID reads the body's workId and puts the body back.
func workID(w http.ResponseWriter, r *http.Request) (string, bool) {
	body, ok := readBody(w, r)
	if !ok {
		return "", false
	}
	var b struct {
		WorkID string `json:"workId"`
	}
	_ = json.Unmarshal(body, &b)
	return strings.TrimSpace(b.WorkID), true
}

// workItem: the side whose ACTIVE agent works on the body's work item; Java when Go has none.
func workItem(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	work, ok := workID(w, r)
	if !ok {
		return
	}
	java := true
	if work != "" {
		if _, err := d.q.FindActiveAgentByWork(r.Context(), work); err == nil {
			java = false
		}
	}
	serve(d, w, r, local, java)
}

// created: a new agent for the body's work item. A live agent on one side keeps the item there
// (no second agent for one item across the two services): an ACTIVE one first, then an
// OBSOLETE one, which a dispatch revives. Otherwise the toggle decides; off or unreadable is
// Java. When the toggle is on and Java cannot say whether it holds the item, nothing is created
// (502).
func created(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	work, ok := workID(w, r)
	if !ok {
		return
	}
	var goLive []store.AgentWorktree
	if work != "" {
		goLive, _ = d.q.ListLiveAgentsByWork(r.Context(), work)
	}
	if len(goLive) > 0 && goLive[0].State == store.AgentActive {
		serve(d, w, r, local, false)
		return
	}
	on := d.toggleOn(r.Context())
	if work == "" || (!on && len(goLive) == 0) {
		// A blank item is refused by either side; Go refuses it when the toggle is on.
		serve(d, w, r, local, !on)
		return
	}
	javaState, err := d.javaAgentState(r.Context(), work)
	if err != nil {
		d.unreachable(w, r, err)
		return
	}
	switch {
	case javaState == store.AgentActive:
		serve(d, w, r, local, true)
	case len(goLive) > 0:
		serve(d, w, r, local, false)
	case javaState == store.AgentObsolete:
		serve(d, w, r, local, true)
	default:
		serve(d, w, r, local, !on)
	}
}

// javaAgentState is the state of the Java service's live agent of a work item: ACTIVE, OBSOLETE,
// or "" when it has none. It asks with the service's own bearer.
func (d *Drain) javaAgentState(ctx context.Context, work string) (string, error) {
	u := *d.java
	u.Path = api + "/agent-dispatches/references"
	u.RawQuery = url.Values{"workId": {work}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	res, err := d.service.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", statusErr(res.StatusCode)
	}
	var refs struct {
		Entries []struct {
			Agent struct {
				State string `json:"state"`
			} `json:"agent"`
		} `json:"entries"`
	}
	if err := json.NewDecoder(res.Body).Decode(&refs); err != nil {
		return "", err
	}
	state := ""
	for _, e := range refs.Entries {
		switch e.Agent.State {
		case store.AgentActive:
			return store.AgentActive, nil
		case store.AgentObsolete:
			state = store.AgentObsolete
		}
	}
	return state, nil
}

// branch: a merge or cleanup goes to the side whose ACTIVE agent owns the branch (its wrapper
// branch, or a branch it pushed); Java when Go has none.
func branch(field string) rule {
	return func(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
		body, ok := readBody(w, r)
		if !ok {
			return
		}
		var b map[string]any
		_ = json.Unmarshal(body, &b)
		name, _ := b[field].(string)
		serve(d, w, r, local, !d.goOwnsBranch(r.Context(), r.URL.Query().Get("repositoryId"), name))
	}
}

func (d *Drain) goOwnsBranch(ctx context.Context, repoID, name string) bool {
	if repoID == "" || name == "" {
		return false
	}
	active, err := d.q.ListActiveAgentsByWrapperBranch(ctx, store.ListActiveAgentsByWrapperBranchParams{
		RepositoryID: repoID, WrapperBranch: name})
	if err == nil && len(active) > 0 {
		return true
	}
	pushed, err := d.q.AgentsOnBranch(ctx, store.AgentsOnBranchParams{RepositoryID: repoID, Branch: name})
	if err != nil {
		return false
	}
	for _, id := range pushed {
		if a, err := d.q.GetAgent(ctx, id); err == nil && a.State == store.AgentActive {
			return true
		}
	}
	return false
}

// both: a release consumed a branch; the agents of both sides that own it learn it. The answer
// is resolved when either resolved, with the agents of both.
func both(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	d.merge(w, r, local, false)
}

// sweep: the branch sweep deletes branches on the one git host both services share, so it runs
// once, on Java, with every Go ACTIVE agent's wrapper branch added to the kept prefixes (Java
// keeps its own agents' branches). Without Java nothing is swept (502).
func sweep(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var b map[string]json.RawMessage
	if json.Unmarshal(body, &b) != nil || b == nil {
		// Malformed: Go refuses it as it would.
		local.ServeHTTP(w, r)
		return
	}
	var keep []string
	if raw, ok := b["keepPrefixes"]; ok {
		_ = json.Unmarshal(raw, &keep)
	}
	agents, err := d.q.ListAttentionCandidates(r.Context())
	if err != nil {
		d.log.Error("could not read the Go agents for the branch sweep", "error", err)
		writeJSON(w, http.StatusInternalServerError, problem{Message: "The request could not be completed."})
		return
	}
	for _, a := range agents {
		if a.State == store.AgentActive && a.WrapperBranch != "" {
			keep = append(keep, a.WrapperBranch)
		}
	}
	if b["keepPrefixes"], err = json.Marshal(keep); err == nil {
		body, err = json.Marshal(b)
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, problem{Message: "The request could not be completed."})
		return
	}
	setBody(r, body)
	d.forward(w, r)
}

// fanIn is the global event stream.
func fanIn(d *Drain, w http.ResponseWriter, r *http.Request, local http.Handler) {
	d.fanIn(w, r, local)
}
