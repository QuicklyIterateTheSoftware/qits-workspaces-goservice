// Package nodescontrol is this service's client of nodes-control's container
// API (qits-5341; nodes-control-goservice docs/contract.md section 14): a
// workspace's container is requested there, and nodes-control places it on a
// node. Every call carries the service's own bearer, whose qits:system passes
// every route there.
//
// There is no published client: this one holds only what the workspaces ask.
package nodescontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// The codes of nodes-control's refusals this service acts on (contract section 14.1).
const (
	CodeNoSpace   = "no-space"
	CodeNodeUnfit = "node-unfit"
	// CodeTooLarge: the requests for containers on the node are together too large. It has nothing to do with
	// memory, and nothing tells when it is over, so the same request is not worth asking again.
	CodeTooLarge         = "too-large"
	CodeEnded            = "ended"
	CodeSecretsLost      = "secrets-lost"
	CodeUnknownContainer = "unknown-container"
	CodeUnknownNode      = "unknown-node"
	CodeInvalidRequest   = "invalid-request"
	// CodeDirectoryRefused: the source is not below /srv/<the project this service's token names>.
	CodeDirectoryRefused = "directory-refused"
)

// The states of a container (ContainerState).
const (
	StateWaiting    = "waiting"
	StatePulling    = "pulling"
	StateStarting   = "starting"
	StateRunning    = "running"
	StateRestarting = "restarting"
	StateStopping   = "stopping"
	StateStopped    = "stopped"
	StateExited     = "exited"
	StateFailed     = "failed"
	StateGone       = "gone"
	StateEnding     = "ending"
	StateNodeAway   = "node-away"
)

// Client calls nodes-control.
type Client struct {
	// BaseURL is its origin, e.g. https://nodes.<domain>.
	BaseURL string
	// HTTP makes the calls; it adds the bearer.
	HTTP *http.Client
}

// New is a client of nodes-control at base, sending the bearer of tokens.
// A logs page may take nodes-control 20 s, so a call may take 30.
func New(base string, tokens httpx.TokenSource) *Client {
	base = strings.TrimRight(base, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{base}}
	return &Client{BaseURL: base, HTTP: &http.Client{Transport: t, Timeout: 30 * time.Second}}
}

// Problem is a refusal of nodes-control: its status and its body.
type Problem struct {
	Status  int
	Code    string
	Message string
	// FreeMemoryNeededMb comes with CodeNoSpace when free memory helps: how much of it the request waits for.
	// Without it the allotment of the service is the reason on a node where allotments apply.
	FreeMemoryNeededMb *int64
	// ByAllotment: the allotment of the service is the reason. Whoever knows that allotments apply on the node sets it: a refusal
	// does not say so itself.
	ByAllotment bool `json:"-"`
	// OthersFirst: this service refused it itself, since another of its workspaces comes first for the memory.
	OthersFirst bool `json:"-"`
	// TurnMb is how much this service has to ask for to have its turn on a node where allotments apply, 0 when no asking helps. It
	// is there when this service refused it itself.
	TurnMb int64 `json:"-"`
	// Maintenance are the nodes that only their maintenance keeps from taking it, with CodeNoSpace. Empty when it is not the reason.
	Maintenance []NodeInMaintenance
}

func (p *Problem) Error() string {
	if p.Message != "" {
		return fmt.Sprintf("nodes-control answered %d %s: %s", p.Status, p.Code, p.Message)
	}
	return fmt.Sprintf("nodes-control answered %d %s", p.Status, p.Code)
}

// AsProblem finds a Problem in err.
func AsProblem(err error) (*Problem, bool) {
	var p *Problem
	ok := errors.As(err, &p)
	return p, ok
}

// Is tells whether err is a refusal with code.
func Is(err error, code string) bool {
	p, ok := AsProblem(err)
	return ok && p.Code == code
}

// Directory is a directory of the node in a request (ContainerDirectory): either a managed directory
// named below /srv/<project>/<component>/<name> (Name, requiring Component on the request), or a
// source path below /srv/<project> (Source). Mutually exclusive. nodes-control never deletes one.
type Directory struct {
	Name     string `json:"name,omitempty"`
	Source   string `json:"source,omitempty"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	Create   bool   `json:"create,omitempty"`
	Cache    bool   `json:"cache,omitempty"`
}

// Restart is a request's restart policy (ContainerRestart).
type Restart struct {
	Policy string `json:"policy"`
}

// RegistryLogin is what a node pulls the image with (ContainerRegistryLogin). It is as secret as Secrets,
// and prints as ***.
type RegistryLogin struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Format is for every verb of fmt.
func (RegistryLogin) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "***") }

// LogValue is for slog, whose JSON would else have the fields.
func (RegistryLogin) LogValue() slog.Value { return slog.StringValue("***") }

// Request is what a container is to be (ContainerRequest). Only the fields
// this service sends are here.
type Request struct {
	Consumer  string `json:"consumer"`
	Project   string `json:"project,omitempty"`
	Component string `json:"component,omitempty"`
	Reference string `json:"reference,omitempty"`
	MemoryMb  int    `json:"memoryMb"`
	Node      string `json:"node,omitempty"`
	Image     string `json:"image"`
	// RegistryLogin alone makes no other request: a container that runs stays.
	RegistryLogin  *RegistryLogin    `json:"registryLogin,omitempty"`
	Entrypoint     []string          `json:"entrypoint,omitempty"`
	Command        []string          `json:"command,omitempty"`
	User           string            `json:"user,omitempty"`
	Environment    map[string]string `json:"environment,omitempty"`
	Secrets        map[string]string `json:"secrets,omitempty"`
	Restart        *Restart          `json:"restart,omitempty"`
	Init           bool              `json:"init,omitempty"`
	SharedMemoryMb int               `json:"sharedMemoryMb,omitempty"`
	Directories    []Directory       `json:"directories,omitempty"`
	// Job: a short container, which may go past the allotment of the service while memory is free. Without it a
	// container is permanent and never does (contract section 14.11). A nodes-control from before the allotments
	// ignores it, as every field it does not know.
	Job bool `json:"job,omitempty"`
	// KeepOnPullFailure: when bumping generation on a running container, keep the old container running while
	// pulling the new image and if the pull fails (nodes-111). Gated by agent ability keep-on-pull-failure.
	KeepOnPullFailure bool `json:"keepOnPullFailure,omitempty"`
}

// NodeRef names a node (NodeRef): its id, which is its target's, and the target's name.
type NodeRef struct {
	ID     string `json:"id"`
	Target string `json:"target"`
}

// MemoryInForce is the memory limit the node's agent last reported as in force (nodes-68).
type MemoryInForce struct {
	MemoryMb int   `json:"memoryMb"`
	Change   int64 `json:"change"`
}

// MemoryWaits says why a lower memory limit is not in force yet (nodes-69).
type MemoryWaits struct {
	CountedMb int    `json:"countedMb"`
	Reason    string `json:"reason"`
}

// Container is a placement as nodes-control shows it (Container), the fields
// this service reads.
type Container struct {
	ID          string     `json:"id"`
	Consumer    string     `json:"consumer"`
	Reference   *string    `json:"reference"`
	Node        NodeRef    `json:"node"`
	MemoryMb    int        `json:"memoryMb"`
	Generation  int64      `json:"generation"`
	Wanted      string     `json:"wanted"`
	State       string     `json:"state"`
	LastState   *string    `json:"lastState"`
	StateSince  time.Time  `json:"stateSince"`
	RequestedAt time.Time  `json:"requestedAt"`
	ExitCode    *int       `json:"exitCode"`
	OutOfMemory bool       `json:"outOfMemory"`
	Problem     *string    `json:"problem"`
	ReportedAt  *time.Time `json:"reportedAt"`
	// MemoryUsedBytes is what it used when its node last reported; nil before.
	MemoryUsedBytes *int64 `json:"memoryUsedBytes"`
	// StoppedByMaintenance: a maintenance of its node has stopped it and starts it again at its end, as a new generation. Its memory
	// stays reserved. False once anybody else stops it or gives it up, and from a nodes-control from before the windows.
	StoppedByMaintenance bool `json:"stoppedByMaintenance,omitempty"`
	// MemoryInForce is the limit currently enforced on the container; nil before reported.
	MemoryInForce *MemoryInForce `json:"memoryInForce"`
	// MemoryWaits explains why a lower requested limit is waiting before taking effect.
	MemoryWaits *MemoryWaits `json:"memoryWaits"`
	// PullFailed is true when a keepOnPullFailure pull failed while the previous generation keeps running (nodes-111).
	// Problem carries the pull failure reason.
	PullFailed bool `json:"pullFailed,omitempty"`
}

// InForceMemoryMb returns the memory limit currently enforced on the container
// as reported by its node agent, or (0, false) when MemoryInForce has not been
// reported (never falling back to desired MemoryMb).
func (c Container) InForceMemoryMb() (int, bool) {
	if c.MemoryInForce != nil && c.MemoryInForce.MemoryMb > 0 {
		return c.MemoryInForce.MemoryMb, true
	}
	return 0, false
}

// EffectiveMemoryMb returns the container memory limit currently in force, falling back to
// the requested MemoryMb when MemoryInForce is not reported.
func (c Container) EffectiveMemoryMb() int {
	if mb, ok := c.InForceMemoryMb(); ok {
		return mb
	}
	return c.MemoryMb
}

// LogLine is a line of a container's logs.
type LogLine struct {
	At     time.Time `json:"at"`
	Stream string    `json:"stream"`
	Text   string    `json:"text"`
}

// Logs is a page of a container's logs (ContainerLogs).
type Logs struct {
	Lines      []LogLine `json:"lines"`
	NextCursor *string   `json:"nextCursor"`
	Problem    *string   `json:"problem"`
}

// Capabilities is what a node's agent found out about its machine (NodeCapabilities).
type Capabilities struct {
	Docker bool `json:"docker"`
}

// Node is a node of the network (Node), the fields this service reads.
type Node struct {
	ID            string       `json:"id"`
	Target        string       `json:"target"`
	LastContactAt *time.Time   `json:"lastContactAt"`
	Capabilities  Capabilities `json:"capabilities"`
	// AllotmentsApply: the allotments of the services decide what each gets there. False too from a nodes-control
	// from before them.
	AllotmentsApply bool `json:"allotmentsApply"`
	// Maintenance is the maintenance that holds now, nil when there is none.
	Maintenance *Maintenance `json:"maintenance"`
}

// Maintenance is a maintenance of a node that holds (Maintenance, contract section 14.13). It may end earlier than it says, or be
// made longer.
type Maintenance struct {
	// Until is nil when it lasts until somebody ends it.
	Until  *time.Time `json:"until"`
	Reason *string    `json:"reason"`
	// Containers is what becomes of the containers there: keep or stop.
	Containers string `json:"containers"`
}

// NodeInMaintenance is a node that its maintenance keeps from taking a container (NodeInMaintenance).
type NodeInMaintenance struct {
	Node   NodeRef    `json:"node"`
	Until  *time.Time `json:"until"`
	Reason *string    `json:"reason"`
}

// ServiceMemory is what one service has of the memory of a node, in MiB (ServiceMemory, contract section 14.11).
type ServiceMemory struct {
	Node NodeRef `json:"node"`
	// Service is the subject of its token.
	Service string `json:"service"`
	// Applies: the allotments of the node decide. While they do not, NewPermanentMb is the free memory.
	Applies bool `json:"applies"`
	// Percent is its allotment, of the usable memory of the node, and AllottedMb what that is; nil without one.
	Percent    *int   `json:"percent"`
	AllottedMb *int64 `json:"allottedMb"`
	// UsedMb are the limits of its containers there.
	UsedMb int64 `json:"usedMb"`
	// NewPermanentMb is the largest new permanent container it can get there now; nil while the node takes none.
	NewPermanentMb *int64 `json:"newPermanentMb"`
}

// MirrorServes says which kinds of mirror a node's agent last reported serving.
type MirrorServes struct {
	Git bool `json:"git"`
}

// MirrorReported is what a node's agent last reported about its mirror.
type MirrorReported struct {
	Serves MirrorServes `json:"serves"`
}

// Mirror is a node's mirror as nodes-control lists it (GET /nodes/api/mirrors).
type Mirror struct {
	Node     NodeRef         `json:"node"`
	Serves   bool            `json:"serves"`
	Reported *MirrorReported `json:"reported"`
}

// ServesGit tells whether the node serves a git mirror.
func (m Mirror) ServesGit() bool {
	if !m.Serves {
		return false
	}
	return m.Reported == nil || m.Reported.Serves.Git
}

// Memory is a node's memory (MemoryUsage).
type Memory struct {
	TotalBytes     int64 `json:"totalBytes"`
	AvailableBytes int64 `json:"availableBytes"`
}

// Resources is what a node's agent last measured (NodeResources), the fields this service reads.
type Resources struct {
	NodeID string  `json:"nodeId"`
	Target string  `json:"target"`
	State  string  `json:"state"`
	Memory *Memory `json:"memory"`
	// ContainerMemory is how nodes-control gives the memory to containers; nil while it is not known.
	ContainerMemory *ContainerMemory `json:"containerMemory"`
}

// ContainerMemory is a node's memory for containers (MemoryForContainers).
type ContainerMemory struct {
	// FreeBytes is what a new container can have there, whoever asks. It is never below 0.
	FreeBytes int64 `json:"freeBytes"`
	// UsableBytes is what containers may use, LimitsBytes the limits of those there, and OthersBytes what everything else there uses.
	// Each is nil when it is not told.
	UsableBytes *int64 `json:"usableBytes"`
	LimitsBytes *int64 `json:"limitsBytes"`
	OthersBytes *int64 `json:"othersBytes"`
}

// Balance is FreeBytes, but below 0 on a node that gave away more than it has. ok is false when it is not told.
func (m *ContainerMemory) Balance() (bytes int64, ok bool) {
	if m == nil || m.UsableBytes == nil || m.LimitsBytes == nil || m.OthersBytes == nil {
		return 0, false
	}
	return *m.UsableBytes - *m.LimitsBytes - *m.OthersBytes, true
}

// PutContainer requests container id, or changes its request (PUT
// /nodes/api/containers/{id}). created is true on a 201: the id was new.
func (c *Client) PutContainer(ctx context.Context, id string, req Request) (Container, bool, error) {
	var out Container
	status, err := c.do(ctx, http.MethodPut, containerPath(id), nil, req, &out, http.StatusCreated, http.StatusOK)
	if err == nil && out.ID == "" {
		err = errors.New("nodes-control answered a container without an id")
	}
	return out, status == http.StatusCreated, err
}

// GetContainer shows container id (GET /nodes/api/containers/{id}). found is
// false when nodes-control knows none: never requested, or given up and gone.
func (c *Client) GetContainer(ctx context.Context, id string) (Container, bool, error) {
	var out Container
	_, err := c.do(ctx, http.MethodGet, containerPath(id), nil, nil, &out, http.StatusOK)
	if Is(err, CodeUnknownContainer) {
		return Container{}, false, nil
	}
	if err == nil && out.ID == "" {
		err = errors.New("nodes-control answered a container without an id")
	}
	return out, err == nil, err
}

// ListContainers shows the containers of consumer, without their inspect
// documents (GET /nodes/api/containers?consumer=).
func (c *Client) ListContainers(ctx context.Context, consumer string) ([]Container, error) {
	var out []Container
	q := url.Values{}
	if consumer != "" {
		q.Set("consumer", consumer)
	}
	if _, err := c.do(ctx, http.MethodGet, "/nodes/api/containers", q, nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("nodes-control answered no list of containers")
	}
	return out, nil
}

// PutContainerMemory changes container id's memory limit (PUT /nodes/api/containers/{id}/memory).
func (c *Client) PutContainerMemory(ctx context.Context, id string, memoryMb int) (Container, error) {
	var out Container
	body := struct {
		MemoryMb int `json:"memoryMb"`
	}{MemoryMb: memoryMb}
	_, err := c.do(ctx, http.MethodPut, containerPath(id)+"/memory", nil, body, &out, http.StatusOK)
	if err == nil && out.ID == "" {
		err = errors.New("nodes-control answered a container without an id")
	}
	return out, err
}

// StartContainer starts container id again (POST .../start): a new
// generation of the same request, with the same volumes.
func (c *Client) StartContainer(ctx context.Context, id string) (Container, error) {
	var out Container
	_, err := c.do(ctx, http.MethodPost, containerPath(id)+"/start", nil, nil, &out, http.StatusOK)
	return out, err
}

// StopContainer stops container id (POST .../stop). Its volumes stay.
func (c *Client) StopContainer(ctx context.Context, id string) (Container, error) {
	var out Container
	_, err := c.do(ctx, http.MethodPost, containerPath(id)+"/stop", nil, nil, &out, http.StatusOK)
	return out, err
}

// GiveUpContainer gives container id up for good (DELETE
// /nodes/api/containers/{id}): its own volumes become orphans. found is false
// when nodes-control knows no such container.
func (c *Client) GiveUpContainer(ctx context.Context, id string) (bool, error) {
	_, err := c.do(ctx, http.MethodDelete, containerPath(id), nil, nil, nil, http.StatusAccepted, http.StatusNoContent)
	if Is(err, CodeUnknownContainer) {
		return false, nil
	}
	return err == nil, err
}

// Logs is the first page of container id's logs, of at most limit lines
// (GET .../logs?limit=).
func (c *Client) Logs(ctx context.Context, id string, limit int) (Logs, error) {
	var out Logs
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	_, err := c.do(ctx, http.MethodGet, containerPath(id)+"/logs", q, nil, &out, http.StatusOK)
	return out, err
}

// ListNodes is every node of the network (GET /nodes/api/nodes).
func (c *Client) ListNodes(ctx context.Context) ([]Node, error) {
	var out []Node
	if _, err := c.do(ctx, http.MethodGet, "/nodes/api/nodes", nil, nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("nodes-control answered no list of nodes")
	}
	return out, nil
}

// ListResources is what each node's agent last measured (GET /nodes/api/resources).
func (c *Client) ListResources(ctx context.Context) ([]Resources, error) {
	var out []Resources
	if _, err := c.do(ctx, http.MethodGet, "/nodes/api/resources", nil, nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("nodes-control answered no list of resources")
	}
	return out, nil
}

// ListMirrors is each node's mirror status (GET /nodes/api/mirrors).
func (c *Client) ListMirrors(ctx context.Context) ([]Mirror, error) {
	var out []Mirror
	if _, err := c.do(ctx, http.MethodGet, "/nodes/api/mirrors", nil, nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("nodes-control answered no list of mirrors")
	}
	return out, nil
}

// ListAllotments is what each service has of the memory of node, by its id or its name (GET /nodes/api/allotments?node=):
// those with an allotment or a container there. A nodes-control from before the allotments does not know the call.
func (c *Client) ListAllotments(ctx context.Context, node string) ([]ServiceMemory, error) {
	var out []ServiceMemory
	if _, err := c.do(ctx, http.MethodGet, "/nodes/api/allotments", url.Values{"node": {node}}, nil, &out, http.StatusOK); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("nodes-control answered no list of allotments")
	}
	return out, nil
}

func containerPath(id string) string { return "/nodes/api/containers/" + url.PathEscape(id) }

// do makes one call and decodes a 2xx answer in ok into out. Another answer
// is a *Problem; no answer is the transport's error.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, in, out any, ok ...int) (int, error) {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("nodes-control could not be asked: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return res.StatusCode, fmt.Errorf("nodes-control's answer could not be read: %w", err)
	}
	for _, s := range ok {
		if res.StatusCode != s {
			continue
		}
		if out != nil && len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return s, fmt.Errorf("nodes-control's answer to %s %s is unreadable: %w", method, path, err)
			}
		}
		return s, nil
	}
	p := &Problem{Status: res.StatusCode}
	var body2 struct {
		Code    string              `json:"code"`
		Message string              `json:"message"`
		Needed  *int64              `json:"freeMemoryNeededMb"`
		Closed  []NodeInMaintenance `json:"maintenance"`
	}
	if json.Unmarshal(raw, &body2) == nil {
		p.Code, p.Message, p.FreeMemoryNeededMb, p.Maintenance = body2.Code, body2.Message, body2.Needed, body2.Closed
	}
	return res.StatusCode, p
}
