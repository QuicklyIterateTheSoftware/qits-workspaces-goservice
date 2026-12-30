package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The second home of a workspace's container (qits-5341): nodes-control places it on a node, and the
// node's agent runs it with the machine's own Docker. A row is placed there when it names a container
// (container_id and node), or when it has no placement yet and placement_node lists nodes. A row placed
// on leases keeps that home until a person gives its volume up or it ends, so existing workspaces finish
// under the runner. Ad-hoc workspaces never come here.

// Consumer is how this service names itself in its requests to nodes-control.
const Consumer = "qits-workspaces"

// homeLease is the home of a row placed on leases (the column home), which keeps it there.
const homeLease = "lease"

// AllNodes, alone in the list, is every node nodes-control has.
const AllNodes = "*"

// The codes of the refusals of a placement on nodes.
const (
	// CodeNoSpace: no node had the memory, or none could take the container now. Nothing is queued.
	CodeNoSpace = "NO_SPACE_AVAILABLE"
	// codeNodesUnavailable: nodes-control did not take a call.
	codeNodesUnavailable = "NODES_CONTROL_UNAVAILABLE"
	// codePrepareFailed starts a runtime error: the shared volumes could not be made ready.
	codePrepareFailed = "WORKSPACE_PREPARATION_FAILED"
	// codeStartBroke starts a runtime error: the start panicked.
	codeStartBroke = "WORKSPACE_START_BROKE"
	// codePlacementNodes: the list of placement nodes was refused.
	codePlacementNodes = "INVALID_PLACEMENT_NODES"
)

// nodeAwayNote starts the runtime detail of a live row whose node nodes-control has not heard of.
const nodeAwayNote = "node away"

const (
	// prepareMemoryMb is what the preparation container may use: jq, and claude --version.
	prepareMemoryMb = 512
	// pullLimit is how long a start waits for the image on its node: the preparation has to end within it,
	// the filling then has its own time.
	pullLimit = 9 * time.Minute
	// sharedMemoryMb is /dev/shm, as the runner gave a workspace (browsers need it).
	sharedMemoryMb = 1024
	// goneAgainWithin: a container gone again this soon after it was started again fails its row.
	goneAgainWithin = 5 * time.Minute
	// containerOrphanAfter is how old a container of this service may be that no row names before
	// the watch gives it up: longer than a filling container lives, pullLimit and then FillTimeout.
	containerOrphanAfter = 20 * time.Minute
	// answerWithin is how long the caller of a start waits for its outcome. The CLI gives up after 30 s, and
	// the agent scheduler makes its starts one after the other.
	answerWithin = 10 * time.Second
	// placeTimeout ends a start that is still looking for a node: each step has a time of its own, but not
	// their sum over many nodes.
	placeTimeout = 30 * time.Minute
	// prepareLogLines is how many of its last lines a failed preparation leaves in runtime_error.
	prepareLogLines = 20
)

// Containers is the part of nodes-control's client the lifecycle uses. *nodescontrol.Client is one.
type Containers interface {
	PutContainer(ctx context.Context, id string, req nodescontrol.Request) (nodescontrol.Container, bool, error)
	PutContainerMemory(ctx context.Context, id string, memoryMb int) (nodescontrol.Container, error)
	GetContainer(ctx context.Context, id string) (nodescontrol.Container, bool, error)
	ListContainers(ctx context.Context, consumer string) ([]nodescontrol.Container, error)
	StartContainer(ctx context.Context, id string) (nodescontrol.Container, error)
	StopContainer(ctx context.Context, id string) (nodescontrol.Container, error)
	GiveUpContainer(ctx context.Context, id string) (bool, error)
	Logs(ctx context.Context, id string, limit int) (nodescontrol.Logs, error)
	ListNodes(ctx context.Context) ([]nodescontrol.Node, error)
	ListResources(ctx context.Context) ([]nodescontrol.Resources, error)
	ListAllotments(ctx context.Context, node string) ([]nodescontrol.ServiceMemory, error)
}

// IsNoSpace tells whether err is a start refused because no node could take the container now
// (CodeNoSpace): the API answers it 409, and nothing is queued.
func IsNoSpace(err error) bool {
	r, ok := AsRefusal(err)
	return ok && r.Code == CodeNoSpace
}

// nodesUnavailable: nodes-control did not take the call, 409 as qits-system's refusals are.
func nodesUnavailable(rowID int64, verb string, err error) *Refusal {
	return &Refusal{Status: http.StatusConflict, Code: codeNodesUnavailable,
		Message: fmt.Sprintf("Workspace %d cannot %s: nodes-control did not take the call (%s)", rowID, verb, err.Error())}
}

// --- the list of nodes ---------------------------------------------------------------------------

// PlacementNodes are the nodes a new placement goes to, in the order they are tried. Empty: every new
// placement is a lease of qits-system.
func (s *Service) PlacementNodes(ctx context.Context) ([]store.PlacementNode, error) {
	return s.q.ListPlacementNodes(ctx)
}

// SetPlacementNodes replaces the whole list, and answers it. Each name is a node nodes-control knows,
// by its target's name, or the list is AllNodes alone; an empty list sends every new placement back to
// leases, and a blank name counts as none. Rows placed on a node before stay there until they are given
// up or end. A node that stays in the list keeps when and by whom it was added.
func (s *Service) SetPlacementNodes(ctx context.Context, names []string, by string) ([]store.PlacementNode, error) {
	refuse := func(format string, args ...any) error {
		return &Refusal{Status: http.StatusBadRequest, Code: codePlacementNodes, Message: fmt.Sprintf(format, args...)}
	}
	clean := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		switch {
		case n == "":
			continue // the CLI's '' for an empty list
		case slices.Contains(clean, n):
			return nil, refuse("The node %s is named twice", n)
		}
		clean = append(clean, n)
	}
	if slices.Contains(clean, AllNodes) && len(clean) > 1 {
		return nil, refuse("%s stands for every node, so it stands alone", AllNodes)
	}
	if len(clean) > 0 && clean[0] != AllNodes {
		if s.Containers == nil {
			return nil, &Refusal{Status: http.StatusConflict, Code: codeNodesUnavailable, Message: "This service has no nodes-control to place workspaces through"}
		}
		known, err := s.followNodes(ctx)
		if err != nil {
			return nil, &Refusal{Status: http.StatusConflict, Code: codeNodesUnavailable,
				Message: "nodes-control could not be asked for its nodes: " + err.Error()}
		}
		for _, n := range clean {
			if !slices.ContainsFunc(known, func(k nodescontrol.Node) bool { return k.Target == n }) {
				return nil, refuse("nodes-control has no node %s", n)
			}
		}
	}
	var out []store.PlacementNode
	err := s.tx(ctx, func(q *store.Queries) error {
		before, err := q.ListPlacementNodes(ctx)
		if err != nil {
			return err
		}
		if err := q.DeletePlacementNodes(ctx); err != nil {
			return err
		}
		now := s.now().UTC().Truncate(time.Microsecond)
		for i, n := range clean {
			p := store.PlacementNode{Name: n, Position: int32(i + 1), AddedAt: now, AddedBy: nullable(strings.TrimSpace(by))}
			if j := slices.IndexFunc(before, func(b store.PlacementNode) bool { return b.Name == n }); j >= 0 {
				p.AddedAt, p.AddedBy = before[j].AddedAt, before[j].AddedBy
			}
			if err := q.InsertPlacementNode(ctx, store.InsertPlacementNodeParams{Name: p.Name, Position: p.Position, AddedAt: p.AddedAt, AddedBy: p.AddedBy}); err != nil {
				return err
			}
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.log().Info("the nodes new workspace placements go to were changed", "nodes", strings.Join(clean, ","), "by", by)
	return out, nil
}

// --- choosing the home ---------------------------------------------------------------------------

// onNodes tells whether the row's next start goes through nodes-control: it names a container placed
// on a node, or it has no placement (none yet, or one given up) and placement_node lists nodes. A
// container id that was claimed but never taken is given up first when the start goes to leases, since
// its answer may have been lost.
func (s *Service) onNodes(ctx context.Context, row store.Workspace) (bool, error) {
	if row.Adhoc || row.LeaseID != nil {
		return false, nil
	}
	if row.ContainerID != nil && row.Node != nil {
		return true, nil
	}
	if deref(row.Home) == homeLease {
		return false, nil
	}
	if s.Containers == nil {
		return false, nil
	}
	// Its container is gone from nodes-control, but its directory is on a node (qits-5400).
	if _, err := s.q.FindUsedWorkspaceDirectory(ctx, row.ID); err == nil {
		return true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	listed, err := s.q.ListPlacementNodes(ctx)
	if err != nil {
		return false, err
	}
	if len(listed) > 0 {
		return true, nil
	}
	if row.ContainerID != nil {
		if err := s.giveUp(ctx, row, "the start goes to a lease", waitsToStart(row)); err != nil {
			return false, err
		}
	}
	return false, nil
}

// PlacesOnNodes tells whether a new workspace is placed through nodes-control now: placement_node
// lists a node. The agent scheduler then does not hold a new workspace back for the slots of qits-system.
func (s *Service) PlacesOnNodes(ctx context.Context) bool {
	yes, err := s.placesOnNodes(ctx)
	return err == nil && yes
}

func (s *Service) placesOnNodes(ctx context.Context) (bool, error) {
	if s.Containers == nil {
		return false, nil
	}
	listed, err := s.q.ListPlacementNodes(ctx)
	return len(listed) > 0, err
}

// placedOnNodes: the row names a container that nodes-control took.
func placedOnNodes(row store.Workspace) bool { return row.ContainerID != nil && row.Node != nil }

// --- the request ---------------------------------------------------------------------------------

// secretEnv are the variables of a lease spec's environment that go in a container request's secrets:
// nodes-control seals them for the node, and no answer shows them again.
var secretEnv = map[string]bool{
	"QITS_TOKEN":                                true,
	"QITS_WORKSPACE_DAEMON_API_TOKEN":           true,
	"QITS_TRUST_ANCHORS":                        true,
	"QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION": true,
}

// nodeVolumes are the Docker names of the shared volumes a workspace mounts on one node: the runner's
// own, so sign-in, caches and sessions are the same for both homes while the move runs.
type nodeVolumes struct {
	credential, m2, pnpm, nodeGit string
	// sessions is the session volume (sessions.go), "" without a project.
	sessions string
}

// runnerVolume is the runner's name of a node volume: qits-system-runner-<purpose>-<id8>, where id8 is
// the first eight characters of the target's id, which is the node's.
func runnerVolume(purpose, nodeID string) string {
	return "qits-system-runner-" + purpose + "-" + id8(nodeID)
}

func id8(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// projectName is a project id the runner takes into a volume name (its names.ProjectIDPattern).
var projectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// volumesOn are the shared volumes on node: the credential volume qits-system reports for its target,
// the runner's defaults for the rest, and an operator's QITS_WORKSPACES_NODE_VOLUMES above both.
// project is the one that names the session volume.
func volumesOn(s config.Lifecycle, node nodescontrol.Node, credentials map[string]string, project string) nodeVolumes {
	id := node.ID
	if u := parseUUID(id); u != nil {
		id = u.String()
	}
	v := nodeVolumes{
		credential: cmp.Or(credentials[id], runnerVolume("dot-claude", id)),
		m2:         runnerVolume("m2", id),
		pnpm:       runnerVolume("pnpm", id),
		nodeGit:    runnerVolume("node-git", id),
	}
	if project != "" && projectName.MatchString(project) {
		v.sessions = runnerVolume("sessions-"+project, id)
	}
	o, ok := s.NodeVolumes[node.ID]
	if !ok {
		o, ok = s.NodeVolumes[node.Target]
	}
	if ok {
		v.credential, v.m2, v.pnpm = cmp.Or(o.Credential, v.credential), cmp.Or(o.M2, v.m2), cmp.Or(o.Pnpm, v.pnpm)
	}
	return v
}

// containerRequest is the request of a workspace's container on node, from the spec a lease would
// carry: the same image, user and environment, the runner's CLAUDE_CONFIG_DIR, --init and /dev/shm,
// the secrets sealed, its own volume at /workspace and the node's shared volumes.
func containerRequest(memoryMb int, rowID int64, spec leases.LeaseSpec, node string, v nodeVolumes) nodescontrol.Request {
	env, secrets := map[string]string{}, map[string]string{}
	for k, val := range spec.Env {
		if secretEnv[k] {
			secrets[k] = val
		} else {
			env[k] = val
		}
	}
	env["CLAUDE_CONFIG_DIR"] = claudeConfigDir
	req := nodescontrol.Request{
		Consumer: Consumer, Reference: workKey(rowID), MemoryMb: memoryMb, Node: node,
		Image: spec.Image, User: spec.User, Environment: env, Restart: &nodescontrol.Restart{Policy: "no"},
		Init: true, SharedMemoryMb: sharedMemoryMb,
		Volumes: []nodescontrol.Mount{{Name: "workspace", Path: "/workspace"}},
		SharedVolumes: []nodescontrol.Mount{
			{Name: v.credential, Path: claudeHome},
			{Name: v.m2, Path: "/caches/m2"},
			{Name: v.pnpm, Path: "/caches/pnpm"},
			{Name: v.nodeGit, Path: "/run/qits-node", ReadOnly: true},
		},
	}
	if len(secrets) > 0 {
		req.Secrets = secrets
	}
	if v.sessions != "" {
		for _, f := range sessionFiles {
			req.SharedVolumes = append(req.SharedVolumes, nodescontrol.Mount{Name: v.sessions, Path: claudeHome + "/" + f.Path, Subpath: f.Path})
		}
	}
	return req
}

// prepareRequest is the preparation container on node: the workspace image, the credential volume at
// /claude-home and the session volume whole, as uid 1000, running prepareScript once.
func prepareRequest(rowID int64, image, node string, v nodeVolumes) nodescontrol.Request {
	shared := []nodescontrol.Mount{{Name: v.credential, Path: claudeHome}}
	if v.sessions != "" {
		shared = append(shared, nodescontrol.Mount{Name: v.sessions, Path: sessionsAt})
	}
	return nodescontrol.Request{
		Consumer: Consumer, Reference: workKey(rowID) + " preparation", MemoryMb: prepareMemoryMb, Node: node,
		Image: image, Entrypoint: []string{"bash"},
		Command:     append([]string{"-c", prepareScript(v.sessions != ""), "qits-prepare"}, sessionEntries()...),
		User:        "1000",
		Environment: map[string]string{"HOME": claudeHome, "CLAUDE_CONFIG_DIR": claudeConfigDir},
		Restart:     &nodescontrol.Restart{Policy: "no"}, SharedVolumes: shared,
		Job: true,
	}
}

// --- preparing the shared volumes ----------------------------------------------------------------

// prepare runs the preparation container on node and gives it up once it has ended: nil when it
// exited 0. A refusal of the request itself (no-space, node-unfit) comes back as nodes-control's
// *nodescontrol.Problem; any other failure as an error that says why, with the container's last lines.
func (s *Service) prepare(ctx context.Context, rowID int64, image, node string, v nodeVolumes, login *nodescontrol.RegistryLogin) error {
	req := prepareRequest(rowID, image, node, v)
	req.RegistryLogin = login
	id := s.jobID(req)
	timeout := cmp.Or(s.Settings.PrepareTimeout, 2*time.Minute)
	limit := max(timeout, pullLimit)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	defer func() {
		bg, done := context.WithTimeout(context.WithoutCancel(ctx), endStartTimeout)
		defer done()
		if _, err := s.Containers.GiveUpContainer(bg, id); err != nil {
			s.log().Warn("could not give a preparation container up; the container watch will", "container", id, "workspace", rowID, "error", err)
		}
	}()
	failed := func(why string) error {
		lines := s.lastLines(ctx, id)
		if lines != "" {
			why += ": " + lines
		}
		return fmt.Errorf("%s: the shared volumes on node %s could not be made ready (%s)", codePrepareFailed, node, why)
	}
	if _, _, err := s.Containers.PutContainer(ctx, id, req); err != nil {
		s.jobRefused(req, id, err)
		if p, ok := nodescontrol.AsProblem(err); ok && (p.Code == nodescontrol.CodeNoSpace || p.Code == nodescontrol.CodeNodeUnfit) {
			return p
		}
		return fmt.Errorf("%s: the preparation container on node %s could not be requested: %w", codePrepareFailed, node, err)
	}
	until := time.Now().Add(timeout)
	for {
		select {
		case <-ctx.Done():
			return failed(s.notEnded(limit))
		case <-time.After(s.pause):
		}
		if time.Now().After(until) {
			return failed(s.notEnded(timeout))
		}
		c, found, err := s.Containers.GetContainer(ctx, id)
		switch {
		case err != nil:
			continue
		case !found:
			return failed("nodes-control does not know it any more")
		}
		if p := s.stoppedMeanwhile(ctx, c); p != nil {
			return p
		}
		switch c.State {
		case nodescontrol.StatePulling:
			until = time.Now().Add(timeout) // the time is for the container, not for its image
		case nodescontrol.StateExited:
			if c.ExitCode != nil && *c.ExitCode == 0 {
				return nil
			}
			code := "no exit code"
			if c.ExitCode != nil {
				code = "exit " + strconv.Itoa(*c.ExitCode)
			}
			return failed(code)
		case nodescontrol.StateFailed, nodescontrol.StateGone, nodescontrol.StateStopped:
			return failed(cmp.Or(deref(c.Problem), "it is "+c.State))
		}
	}
}

// notEnded says why a container of a start is not waited for any more.
func (s *Service) notEnded(timeout time.Duration) string {
	if s.background().Err() != nil {
		return serviceStopped
	}
	return "it did not end within " + javaDuration(timeout)
}

// lastLines are the last lines of a container's logs, for a runtime error; "" when there are none.
func (s *Service) lastLines(ctx context.Context, id string) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endStartTimeout)
	defer cancel()
	page, err := s.Containers.Logs(ctx, id, 1000)
	if err != nil {
		return ""
	}
	lines := page.Lines
	if len(lines) > prepareLogLines {
		lines = lines[len(lines)-prepareLogLines:]
	}
	texts := make([]string, 0, len(lines))
	for _, l := range lines {
		if t := strings.TrimSpace(l.Text); t != "" {
			texts = append(texts, t)
		}
	}
	return strings.Join(texts, "\n")
}

// --- the start -----------------------------------------------------------------------------------

// candidate is a node a placement is requested on, pinned: the shared volumes are named by it.
type candidate struct {
	node nodescontrol.Node
}

// candidates are the nodes the row's container is requested on, in turn: its own node once it has one,
// else the listed nodes in their order, or with AllNodes every node with Docker, the most free memory
// first. The shared volumes are named by the node, so a node is always pinned.
func (s *Service) candidates(ctx context.Context, row store.Workspace) ([]candidate, []string, error) {
	known, err := s.Containers.ListNodes(ctx)
	if err != nil {
		return nil, nil, err
	}
	// Nobody can tell two nodes of one name apart in a request.
	double := doubleNames(known)
	known = slices.DeleteFunc(known, func(n nodescontrol.Node) bool { return double[n.Target] })
	byName := map[string]nodescontrol.Node{}
	for _, n := range known {
		byName[n.Target] = n
	}
	var names []string
	if row.Node != nil {
		names = []string{*row.Node}
	} else {
		listed, err := s.q.ListPlacementNodes(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, l := range listed {
			names = append(names, l.Name)
		}
		if len(names) == 1 && names[0] == AllNodes {
			names = s.byFreeMemory(ctx, known)
		}
	}
	var out []candidate
	var unknown []string
	for _, n := range names {
		node, ok := byName[n]
		if !ok {
			if double[n] {
				n += " (two nodes have this name: rename one)"
			}
			unknown = append(unknown, n)
			continue
		}
		out = append(out, candidate{node: node})
	}
	return out, unknown, nil
}

// byFreeMemory are the names of the nodes with Docker, the most available memory first. Resources that
// cannot be read leave the order of the list.
func (s *Service) byFreeMemory(ctx context.Context, known []nodescontrol.Node) []string {
	free := map[string]int64{}
	if res, err := s.Containers.ListResources(ctx); err == nil {
		for _, r := range res {
			if r.Memory != nil {
				free[r.Target] = r.Memory.AvailableBytes
			}
		}
	}
	var names []string
	for _, n := range known {
		if n.Capabilities.Docker {
			names = append(names, n.Target)
		}
	}
	sort.SliceStable(names, func(i, j int) bool { return free[names[i]] > free[names[j]] })
	return names
}

// credentialVolumes are the targets' credential volumes, empty when qits-system cannot tell them now:
// the runner's default name stands in.
func (s *Service) credentialVolumes(ctx context.Context) map[string]string {
	if s.CredentialVolumes == nil {
		return nil
	}
	got, err := s.CredentialVolumes.CredentialVolumes(ctx)
	if err != nil {
		s.log().Warn("qits-system could not tell the credential volumes; the runner's default names stand in", "error", err)
		return nil
	}
	return got
}

// claimContainer is the row's container id: the one it names, else a new one written on the row before
// it is requested.
func (s *Service) claimContainer(ctx context.Context, row store.Workspace) (uuid.UUID, error) {
	if row.ContainerID != nil {
		return *row.ContainerID, nil
	}
	id := uuid.New()
	if _, err := s.q.ClaimContainerID(ctx, store.ClaimContainerIDParams{ID: row.ID, ContainerID: id}); err != nil {
		return uuid.Nil, err
	}
	again, err := s.q.GetWorkspace(ctx, row.ID)
	if err != nil {
		return uuid.Nil, err
	}
	if again.ContainerID == nil {
		return uuid.Nil, errors.New("the workspace could take no container id")
	}
	return *again.ContainerID, nil
}

// freeMiB reads the MiB a no-space message of nodes-control says the best node has.
var freeMiB = regexp.MustCompile(`has free is (\d+) MiB`)

// bestRefusal is the refusal of the node with the most free memory, else the last one.
func bestRefusal(refusals []*nodescontrol.Problem) *nodescontrol.Problem {
	var best *nodescontrol.Problem
	bestFree := int64(-1)
	for _, p := range refusals {
		if m := freeMiB.FindStringSubmatch(p.Message); m != nil {
			if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > bestFree {
				best, bestFree = p, n
			}
		}
	}
	if best == nil && len(refusals) > 0 {
		best = refusals[len(refusals)-1]
	}
	return best
}

// What noSpaceText says when the reason is not that the memory is used, by which the issue of a desk finds what helps (memoryAdvice).
const (
	noNodeTakesIt = "no node can take the workspace now: "
	noNodeKnown   = "nodes-control knows none of the nodes "
	noNodeListed  = "no node is listed for workspaces"
)

// noSpaceText is what the row and the caller read when no node took the container.
func noSpaceText(refusals []*nodescontrol.Problem, unknown []string) string {
	var open []*nodescontrol.Problem
	var closed []string
	for _, p := range refusals {
		if len(p.Maintenance) == 0 {
			open = append(open, p)
		} else {
			closed = append(closed, strings.TrimPrefix(closedBy(p).Message, noSpacePrefix+": "))
		}
	}
	if len(closed) > 0 {
		windows := strings.Join(closed, "; ")
		if len(open) == 0 {
			return noSpacePrefix + ": " + windows
		}
		return noSpaceText(open, nil) + "; " + windows
	}
	if p := bestRefusal(refusals); p != nil {
		msg := strings.TrimSpace(p.Message)
		if p.Code == nodescontrol.CodeNoSpace {
			if !strings.HasPrefix(msg, "no space available") {
				msg = "no space available: " + msg
			}
			return msg
		}
		return noSpacePrefix + ": " + noNodeTakesIt + msg
	}
	if len(unknown) > 0 {
		return noSpacePrefix + ": " + noNodeKnown + strings.Join(unknown, ", ") + sayWhoIsMissing(unknown)
	}
	return noSpacePrefix + ": " + noNodeListed
}

// placing is a start on nodes-control that this process is making.
type placing struct {
	tokenID string
	// process narrates it, nil when nothing does.
	process *Process
}

// place runs startOnNodes on its own time: filling a workspace takes minutes, and the start must not end
// with the request of a browser tab that was closed. The caller gets the outcome when it is there within
// answerWithin, else the process that goes on telling, as from a start that waits.
func (s *Service) place(ctx context.Context, row, current store.Workspace, repo RepositoryWithProject, spec leases.LeaseSpec,
	tokenID, unconfigured string, narrate bool) (string, error) {
	p := &placing{tokenID: tokenID}
	if narrate {
		p.process = s.beginProcess(row.ID)
		p.process.OpenSegment(segQueued)
		p.process.AppendLine(segQueued, "Asking nodes-control for a container.")
		if unconfigured != "" {
			p.process.AppendLine(segQueued, "Starting without the agent configuration, so without its prompts and MCP servers: "+unconfigured)
		}
	}
	s.mu.Lock()
	s.placing[row.ID] = p
	if narrate {
		s.starts[row.ID] = p.process
	}
	s.mu.Unlock()
	own, cancel := context.WithTimeout(context.WithoutCancel(ctx), placeTimeout)
	stop := context.AfterFunc(s.background(), cancel) // the service ends
	type outcome struct {
		id  string
		err error
	}
	done := make(chan outcome, 1)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		defer stop()
		id, err := s.startOnNodes(own, row, current, repo, spec, tokenID, unconfigured, p.process, narrate)
		if err != nil && s.background().Err() != nil {
			// The next process goes on with it (endStartTo).
			if id, err = "", nil; p.process != nil {
				id = p.process.ID
			}
		}
		s.mu.Lock()
		if s.placing[row.ID] == p {
			delete(s.placing, row.ID)
		}
		s.mu.Unlock()
		done <- outcome{id, err}
	}()
	t := time.NewTimer(s.answerWithin)
	defer t.Stop()
	select {
	case o := <-done:
		return o.id, o.err
	case <-ctx.Done():
	case <-t.C:
	}
	if p.process == nil {
		return "", nil
	}
	return p.process.ID, nil
}

// placingNow is the start this process is making for the row, nil when there is none or when a stop or a
// delete has taken its token off the row since.
func (s *Service) placingNow(row store.Workspace) *placing {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.placing[row.ID]; p != nil && p.tokenID == deref(row.CommissionedTokenID) {
		return p
	}
	return nil
}

// StartsNow tells whether this process is making a start of the row on nodes-control. The row keeps its
// status until the container is requested.
func (s *Service) StartsNow(row store.Workspace) bool { return s.placingNow(row) != nil }

// joinPlacing answers the process of the start p to another one of the same row.
func (s *Service) joinPlacing(row store.Workspace, p *placing, narrate bool) string {
	if p.process != nil {
		return p.process.ID
	}
	if !narrate {
		return ""
	}
	process := s.Processes.Begin(row.ID)
	process.CompleteNoOp(segQueued, "The workspace is starting already.")
	return process.ID
}

// startOnNodes is beginStart's second half for a row placed through nodes-control, once its token is
// minted and its spec composed: the shared volumes are made ready on each candidate node in turn and
// the container is requested there, until a node takes it. A row whose container stopped keeps its id
// and node, so its /workspace comes back. When no node takes it, the row stays STOPPED with "no space
// available" and the start answers CodeNoSpace. Nothing is queued, but for a node whose percentages apply
// (allotments.go): refused there for memory, the start waits by itself.
func (s *Service) startOnNodes(ctx context.Context, row, current store.Workspace, repo RepositoryWithProject, spec leases.LeaseSpec,
	tokenID, unconfigured string, process *Process, narrate bool) (answer string, failure error) {
	slot := s.expectProvision(row.ID)
	giveUp := func() {
		s.forgetStart(row.ID, process)
		s.forgetProvisionSlot(row.ID, slot)
	}
	defer func() {
		if r := recover(); r != nil {
			why := s.startBroke(row.ID, r)
			giveUp()
			answer, failure = s.failUnplaceable(ctx, row, tokenID, why, process, narrate)
		}
	}()
	unavailableNow := func(err error) (string, error) {
		giveUp()
		r := nodesUnavailable(row.ID, "start", err)
		s.noteNoStart(ctx, row, tokenID, codeNodesUnavailable+": "+err.Error())
		if process != nil {
			process.CompleteNoOp(segQueued, r.Message)
		}
		return "", r
	}
	// Before anything looks for the row's directory: its node can have another name since.
	if _, err := s.followNodes(ctx); err != nil {
		return unavailableNow(err)
	}
	if current.Node != nil {
		again, err := s.q.GetWorkspace(ctx, row.ID)
		if err != nil {
			return unavailableNow(err)
		}
		current.Node = again.Node
	}
	id, err := s.claimContainer(ctx, current)
	if err != nil {
		return unavailableNow(err)
	}
	current.ContainerID = &id
	dir, err := s.directoryFor(ctx, &current, repo)
	if err != nil {
		giveUp()
		return s.failUnplaceable(ctx, row, tokenID, codeFillFailed+": "+err.Error(), process, narrate)
	}
	cands, unknown, err := s.candidates(ctx, current)
	if err != nil {
		return unavailableNow(err)
	}
	var credentials map[string]string
	var room measured
	if len(cands) > 0 {
		credentials = s.credentialVolumes(ctx)
		// What each node keeps for qits-system's releases is no room for a workspace (qits-5341).
		if room, err = s.measure(ctx, &current); err != nil {
			return unavailableNow(err)
		}
	}
	memoryMb, err := s.containerMemoryMb(ctx, row)
	if err != nil {
		return unavailableNow(err)
	}
	size := int64(memoryMb) * mib
	cands = room.roomFirst(s, cands, size)
	project, err := s.sessionsProject(ctx, current, repo, dir != nil)
	if err != nil {
		giveUp()
		return s.failUnplaceable(ctx, row, tokenID, sessionsUntold+err.Error(), process, narrate)
	}
	var refusals []*nodescontrol.Problem
	var placed *nodescontrol.Container
	// waitsForRoom: a node whose percentages apply refused it for memory. fullAsked: one without the room was asked.
	waitsForRoom, fullAsked := false, false
	for _, c := range cands {
		node := c.node.Target
		on := room.applies(node)
		full := noRoomOn(room, s, node, size)
		waitsForRoom = waitsForRoom || on && full != nil
		if p := full; p != nil && (!on || fullAsked || len(p.Maintenance) > 0 || p.OthersFirst && p.TurnMb == 0) {
			if process != nil {
				process.AppendLine(segQueued, "Node "+node+" cannot take it: "+p.Message)
			}
			refusals = append(refusals, p)
			continue
		}
		filling := dir != nil && dir.fill != nil
		if p := s.whyNotFilled(room, c.node); filling && p != nil {
			if process != nil {
				process.AppendLine(segQueued, "Node "+node+" cannot take it: "+p.Message)
			}
			refusals = append(refusals, p)
			continue
		}
		v := volumesOn(s.Settings, c.node, credentials, project)
		like := readiness{node: node, image: spec.Image, volumes: v}
		if dir != nil {
			like.directory = dir.path
		}
		refused := func(p *nodescontrol.Problem) {
			if p.Code == nodescontrol.CodeNoSpace && !on {
				on = s.mayApply(ctx, node) // switched on since
			}
			if len(p.Maintenance) > 0 {
				p, waitsForRoom = closedBy(p), waitsForRoom || on // nothing to keep a turn for
			} else if p.Code == nodescontrol.CodeNoSpace && on {
				s.noteAsked(row.ID)
				waitsForRoom, fullAsked = true, fullAsked || full != nil
				p = toldByShare(p, node, full)
			}
			if process != nil {
				process.AppendLine(segQueued, "Node "+node+" cannot take it: "+p.Message)
			}
			refusals = append(refusals, p)
		}
		makeReady := func() error {
			if process != nil {
				process.AppendLine(segQueued, "Making the shared volumes ready on node "+node+".")
			}
			login, forgetLogin := s.imageLogin(ctx, workKey(row.ID)+" preparation", node, spec.Image)
			defer forgetLogin() // both have ended
			// Both take seconds, so the directory is filled meanwhile.
			prepared := make(chan error, 1)
			go func() {
				defer func() {
					if r := recover(); r != nil {
						prepared <- errors.New(s.startBroke(row.ID, r))
					}
				}()
				prepared <- s.prepare(ctx, row.ID, spec.Image, node, v, login)
			}()
			var unfilled error
			if filling {
				if process != nil {
					process.AppendLine(segQueued, "Filling the workspace from the git mirror of node "+node+".")
				}
				var said string
				if said, unfilled = s.fill(ctx, row.ID, spec, node, *dir, login); unfilled == nil && said != "" && process != nil {
					process.AppendLine(segQueued, said)
				}
			}
			return cmp.Or(<-prepared, unfilled)
		}
		ready, again := false, false
		if on {
			ready, again = s.isReady(ctx, row.ID, like, filling)
		}
		if !ready {
			if err := makeReady(); err != nil {
				if p, ok := nodescontrol.AsProblem(err); ok {
					refused(p)
					continue
				}
				giveUp()
				return s.failUnplaceable(ctx, row, tokenID, err.Error(), process, narrate)
			}
			if on {
				s.noteReady(row.ID, like)
			}
		}
		request := containerRequest(memoryMb, row.ID, spec, node, v)
		if dir != nil {
			mountDirectory(&request, dir.path)
		}
		var forgetLogin func()
		request.RegistryLogin, forgetLogin = s.imageLogin(ctx, workKey(row.ID), node, spec.Image)
		got, p, now, err := s.placeOn(ctx, current, tokenID, node, size, request)
		if _, no := nodescontrol.AsProblem(err); no || p != nil || errors.Is(err, errOvertaken) {
			forgetLogin() // nothing pulls with it
		}
		if errors.Is(err, errOvertaken) {
			giveUp()
			return s.leaveAlone(row, startOvertaken, err.Error(), process, narrate)
		}
		if err == nil && p == nil {
			placed = &got
			break
		}
		if p != nil {
			// Another start took the room while this one prepared, or comes first.
			waitsForRoom = waitsForRoom || now
			if process != nil {
				process.AppendLine(segQueued, "Node "+node+" cannot take it: "+p.Message)
			}
			refusals = append(refusals, p)
			continue
		}
		p, ok := nodescontrol.AsProblem(err)
		switch {
		case ok && (p.Code == nodescontrol.CodeNoSpace || p.Code == nodescontrol.CodeNodeUnfit):
			on = on || now
			refused(p)
			if again && p.Code == nodescontrol.CodeNoSpace && len(p.Maintenance) == 0 {
				// Only now, since it takes a while: the turn goes from the request before.
				if err := makeReady(); err != nil {
					s.log().Info("a waiting workspace could not be made ready again; the next try does it", "workspace", row.ID, "node", node, "error", err)
					s.forgetReady(row.ID, like)
				} else {
					s.noteReady(row.ID, like)
				}
			}
		case ok && (on || now) && p.Code == nodescontrol.CodeTooLarge:
			giveUp()
			return s.failUnplaceable(ctx, row, tokenID, tooLarge(node, p), process, narrate)
		case ok && p.Code == nodescontrol.CodeEnded:
			// The id was given up behind this row's back: the next start takes a new one.
			s.forgetContainer(ctx, row.ID, id)
			return unavailableNow(err)
		default:
			return unavailableNow(err)
		}
	}
	if placed == nil {
		giveUp()
		why := whyNoNode(refusals, unknown)
		if waitsToStart(row) || waitsForRoom {
			why += waitsOn(refusals)
		}
		if _, err := s.endStartWaiting(ctx, row, tokenID, why, apigen.WorkspaceRuntimeStatusStopped.String(), waitsForRoom); err != nil {
			s.log().Warn("could not write why a workspace did not start; the sweep will", "workspace", row.ID, "error", err)
		}
		if process != nil {
			process.FailProvision(why)
		}
		s.log().Info("no node took a workspace's container", "workspace", row.ID, "why", why)
		return "", &Refusal{Status: http.StatusConflict, Code: CodeNoSpace, Message: why}
	}
	s.forgetTurn(row.ID)
	var n int64
	// Renamed while the start ran: its directory is to be found under the name that is recorded, else it would end.
	at, err := s.followNode(ctx, placed.Node)
	if err == nil && at == "" && dir != nil {
		err = errNotAtDirectory
	}
	if err == nil {
		n, err = s.recordContainer(ctx, store.RecordContainerParams{ID: row.ID, ContainerID: id, Node: cmp.Or(at, placed.Node.Target),
			Generation: placed.Generation, AgentConfigurationError: truncated(unconfigured), TokenID: tokenID}, dir)
	}
	if errors.Is(err, errNotAtDirectory) {
		s.log().Warn("a workspace's container came to another machine than its directory, and is given up", "workspace", row.ID, "container", id, "node", placed.Node.Target)
		if _, gone := s.Containers.GiveUpContainer(ctx, id.String()); gone != nil {
			s.log().Warn("could not give the container up; the container watch will", "container", id, "error", gone)
		}
		s.forgetContainer(ctx, row.ID, id)
		return unavailableNow(err)
	}
	if err != nil || n == 0 {
		s.log().Info("a workspace moved while its container was requested", "workspace", row.ID, "container", id, "error", err)
		giveUp()
		if err != nil {
			s.noteNoStart(ctx, row, tokenID, containerUnwritten+err.Error())
		}
		if process != nil {
			process.CompleteNoOp(segQueued, "The workspace is not stopped any more — nothing to start.")
			return process.ID, nil
		}
		return "", nil
	}
	if process != nil {
		process.SettleSegment(segQueued, true)
		process.OpenSegment(segContainer)
		process.AppendLine(segContainer, "nodes-control placed the container on node "+placed.Node.Target+".")
	}
	s.log().Info("a workspace's container was requested", "workspace", row.ID, "container", id, "node", placed.Node.Target,
		"generation", placed.Generation, "state", placed.State)
	s.changedHint(row.Repository().Key(), row.ID)
	s.applyContainer(ctx, *placed)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.follow(s.background(), id.String(), row.ID)
	}()
	if process != nil {
		return process.ID, nil
	}
	return "", nil
}

// startBroke logs a panic of a start with its stack, which would else end the service, and says it for
// the row.
func (s *Service) startBroke(rowID int64, r any) string {
	s.log().Error("a workspace's start panicked", "workspace", rowID, "panic", r, "stack", string(debug.Stack()))
	return fmt.Sprintf("%s: the start ended on a fault in qits-workspaces (%v); start the workspace again", codeStartBroke, r)
}

// errOvertaken: a stop, a delete or another start took the token of this start off its row.
var errOvertaken = errors.New("it was stopped before its container was requested")

// placeOn requests the container on node once the node's room is measured again, both under the node's
// advisory lock so that two starts, in this process or another, cannot both take the last place: the
// preparation before it ran without the lock, and nodes-control knows only the measured memory, not the
// partition. The lock is held for the measurement and the request only. A node without room comes back
// as a no-space problem and no error. One whose percentages apply, which on tells, is asked all the same: nodes-control
// decides there, and its refusal keeps this service's turn. When another start comes first (precedence.go), it is asked for the memory
// of both, if the percentage leaves that. One that is granted without room for it here may be taken back.
//
// The start's token is read under the lock too: the container's id is the row's, so the request of a
// start that was stopped meanwhile would replace the container of a newer one. That is errOvertaken.
//
// The transaction holds a connection while it waits for the lock, and measure needs a second one, so
// starts that came at once would take the whole pool: one at a time in this process.
func (s *Service) placeOn(ctx context.Context, row store.Workspace, tokenID, node string, size int64, req nodescontrol.Request) (
	got nodescontrol.Container, refused *nodescontrol.Problem, on bool, err error) {
	err = s.lockedNode(ctx, node, func(q *store.Queries) error {
		room, err := s.measure(ctx, &row)
		if err != nil {
			return err
		}
		on = room.applies(node)
		p := noRoomOn(room, s, node, size)
		if p != nil && (!on || len(p.Maintenance) > 0 || p.OthersFirst && p.TurnMb == 0) {
			refused = p
			return nil
		}
		now, err := q.GetWorkspace(ctx, row.ID)
		if err != nil {
			return err
		}
		if deref(now.CommissionedTokenID) != tokenID {
			return errOvertaken
		}
		if p != nil && p.OthersFirst {
			both := req
			both.MemoryMb = int(p.TurnMb)
			_, _, err = s.Containers.PutContainer(ctx, row.ContainerID.String(), both)
			if nodescontrol.Is(err, nodescontrol.CodeNoSpace) {
				return p // its own text names a size that nobody asked for
			}
			if err != nil {
				return err
			}
			// Both fit by now: the container gets its own size, and the other one has the rest.
		}
		if got, _, err = s.Containers.PutContainer(ctx, row.ContainerID.String(), req); err == nil && !room.room(s, node).fits(size) {
			refused, err = s.takenBack(ctx, row, node, size)
		}
		return err
	})
	return got, refused, on, err
}

// follow reads a container just requested until it runs, or its row is not PROVISIONING under it any
// more, so a start does not wait for the watch's next pass.
func (s *Service) follow(ctx context.Context, containerID string, rowID int64) {
	deadline := s.now().Add(s.Settings.ProvisionTimeout)
	for s.now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.pause):
		}
		row, err := s.q.GetWorkspace(ctx, rowID)
		if err != nil || row.ContainerID == nil || row.ContainerID.String() != containerID ||
			row.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
			return
		}
		if s.awaits(row) {
			return
		}
		c, found, err := s.Containers.GetContainer(ctx, containerID)
		if err != nil {
			continue
		}
		if !found {
			return
		}
		s.applyContainer(ctx, c)
	}
}

// --- stop, give up -------------------------------------------------------------------------------

// stopOnNodes stops a row's container on its node: the row is STOPPED and its volume stays.
func (s *Service) stopOnNodes(ctx context.Context, row store.Workspace, by string) error {
	why := reason("stop-container", by)
	id := *row.ContainerID
	err := s.ending(ctx, row, func() error { _, err := s.Containers.StopContainer(ctx, id.String()); return err })
	unknown := nodescontrol.Is(err, nodescontrol.CodeUnknownContainer) || nodescontrol.Is(err, nodescontrol.CodeEnded)
	if err != nil && !unknown {
		return nodesUnavailable(row.ID, "stop", err)
	}
	var was, token string
	err = s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if w.Status != apigen.WorkspaceStatusActive.String() || w.ContainerID == nil || *w.ContainerID != id {
			return nil
		}
		was = w.RuntimeStatus
		token = clearToken(&w)
		w.RuntimeStatus, w.RuntimeError, w.QueuedAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil
		clearRecreate(&w)
		if unknown {
			clearContainer(&w)
		}
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil {
		return err
	}
	s.Tokens.Delete(ctx, token)
	s.abandonStart(row.ID, "Stopped.", true)
	s.changedHint(row.Repository().Key(), row.ID)
	if live(was) {
		s.noteWithout(row.ID)
	}
	s.stoppedBy(ctx, row, was, by, why)
	return nil
}

// GiveUpPlacement gives the row's container up (qits-5341): nodes-control ends it, its own volume
// becomes an orphan there, which is deleted after a week, and the row is STOPPED with no container and
// no node. The next start gets a new placement with an empty /workspace. A directory in the place of the
// volume ends too (qits-5400). A row with no container is left as it is; a lease is no placement this gives up (delete-container is).
func (s *Service) GiveUpPlacement(ctx context.Context, rowID int64, by string) error {
	row, err := s.requireOnNode(ctx, rowID)
	if err != nil {
		return err
	}
	if row.ContainerID == nil {
		return s.endDirectories(ctx, s.q, row.ID)
	}
	return s.giveUp(ctx, row, reason("give-up-placement", by), false)
}

// giveUp gives the row's container up and takes it off the row, which an ACTIVE row survives STOPPED.
// With restart its next start waits (qits-5432), from the same write on. A caller that went away once
// nodes-control took the giving-up does not stop the rest.
func (s *Service) giveUp(ctx context.Context, row store.Workspace, why string, restart bool) error {
	return s.giveUpThen(ctx, row, why, func(store.Workspace) bool { return restart }, false)
}

// giveUpThen is giveUp, where restart tells of the row as it is when its container is taken off it.
// With tellBeforeDelete, any used directory is marked so somebody is told before it is deleted (qits-6005).
func (s *Service) giveUpThen(ctx context.Context, row store.Workspace, why string, restart func(w store.Workspace) bool, tellBeforeDelete bool) error {
	if s.Containers == nil {
		return nodesUnavailable(row.ID, "give its placement up", errors.New("this service has no nodes-control"))
	}
	id := *row.ContainerID
	if err := s.ending(ctx, row, func() error { _, err := s.Containers.GiveUpContainer(ctx, id.String()); return err }); err != nil {
		return nodesUnavailable(row.ID, "give its placement up", err)
	}
	ctx = context.WithoutCancel(ctx)
	var was, token string
	active := false
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if w.ContainerID == nil || *w.ContainerID != id {
			return nil
		}
		if tellBeforeDelete {
			err = s.endDirectoriesToTell(ctx, q, w.ID)
		} else {
			err = s.endDirectories(ctx, q, w.ID)
		}
		if err != nil {
			return err
		}
		again := restart(w)
		was, token = w.RuntimeStatus, clearToken(&w)
		clearContainer(&w)
		if active = w.Status == apigen.WorkspaceStatusActive.String(); active {
			since := w.QueuedAt
			w.RuntimeStatus, w.RuntimeError, w.QueuedAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil
			clearRecreate(&w)
			if again {
				s.setWaiting(&w, since, waitingFor(deref(row.Node)))
			}
		}
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil {
		return err
	}
	s.log().Info("a workspace's placement was given up", "workspace", row.ID, "container", id, "node", deref(row.Node), "why", why)
	s.Tokens.Delete(ctx, token)
	if !active {
		return nil
	}
	s.abandonStart(row.ID, "The placement was given up.", true)
	s.changedHint(row.Repository().Key(), row.ID)
	if live(was) {
		s.noteWithout(row.ID)
		s.containerStopped(ctx, row.ID, row.Repository().Key(), "", why)
	}
	return nil
}

// releaseContainer gives a resolved row's container up without standing in the way of the
// resolution: what fails, the container watch asks again.
func (s *Service) releaseContainer(ctx context.Context, row store.Workspace) {
	if err := s.giveUp(ctx, row, releasedReason, false); err != nil {
		s.log().Warn("could not give a resolved workspace's container up; the container watch will", "workspace", row.ID, "error", err)
	}
}

// forgetContainer takes a container id nodes-control will not take any more off the row.
func (s *Service) forgetContainer(ctx context.Context, rowID int64, id uuid.UUID) {
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, rowID)
		if err != nil || w.ContainerID == nil || *w.ContainerID != id {
			return err
		}
		clearContainer(&w)
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.log().Warn("could not take a container id off a workspace", "workspace", rowID, "error", err)
	}
}

// clearContainer takes the container off a row; its placement stays as it was. The next container
// counts its generations from 1, so the generation whose outOfMemory was told goes too.
func clearContainer(row *store.Workspace) {
	row.ContainerID, row.Node, row.ContainerGeneration, row.ContainerGoneAt = nil, nil, nil, nil
	row.ContainerOomGeneration = nil
	row.ContainerMemoryMb, row.ContainerMemoryTargetMb, row.ContainerMemoryWaits = nil, nil, nil
}
