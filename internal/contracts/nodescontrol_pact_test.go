package contracts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	systemgoldenmasters "qits.wohlben.eu/qits-system-golden-masters"
	nodescontrolgm "qits.wohlben.eu/qits-workspaces-goservice/internal/contracts/foreign/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

// targetsClient is the call site of the reads of qits-system's target list.
const targetsClient = "internal/lifecycle.TargetVolumeClient.targets"

// The client site of every call to nodes-control, as the call guard names it.
const nodesClient = "internal/nodescontrol.Client.do"

// stateBearer is a provider state's Authorization value as the client's token source.
type stateBearer string

func (b stateBearer) Token(context.Context) (string, error) {
	return strings.TrimPrefix(string(b), "Bearer "), nil
}

func nodesOf(base string, op contracts.Operation) *nodescontrol.Client {
	return nodescontrol.New(base, stateBearer(op.Params["authorization"]))
}

// pullLogin is what each request pulls its image with (qits-5487).
var pullLogin = &nodescontrol.RegistryLogin{Username: "token", Password: "qits_tok_contract"}

// workspaceRequest is a workspace container's request as the lifecycle makes it (containerRequest in
// internal/lifecycle/nodes.go), pinned to node unless it is "": the provider's states answer by the
// container, and only the shape is this service's promise. 2048 MiB, as the states record, so a node
// with Docker has the room.
// Source-based directories (/workspace, /run/qits-node, sessions) are added by inDirectory for the
// project-qits provider state because admin states have no caller project.
func workspaceRequest(node string) nodescontrol.Request {
	return nodescontrol.Request{
		Consumer: lifecycle.Consumer, Project: lifecycle.PlatformProject, Component: lifecycle.Consumer,
		Reference: "ws-1", MemoryMb: 2048, Node: node,
		Image: "registry.qits.example.test/qits/workspace:2026.1226.120000", RegistryLogin: pullLogin, User: "1000",
		Environment: map[string]string{"CLAUDE_CONFIG_DIR": "/claude-home/.claude", "QITS_WORKSPACE_DAEMON_WORKSPACE_ID": "ws-1"},
		Secrets:     map[string]string{"QITS_TOKEN": "qits_tok_contract"},
		Restart:     &nodescontrol.Restart{Policy: "no"}, Init: true, SharedMemoryMb: 1024,
		Directories: []nodescontrol.Directory{
			{Name: "work-ws-1", Path: "/workspace"},
			{Name: "dot-claude", Path: "/claude-home"},
			{Name: "m2", Path: "/caches/m2", Cache: true},
			{Name: "pnpm", Path: "/caches/pnpm", Cache: true},
		},
	}
}

// prepareRequest is the preparation container before a start (prepareRequest in nodes.go).
func prepareRequest(node string) nodescontrol.Request {
	return nodescontrol.Request{
		Consumer: lifecycle.Consumer, Project: lifecycle.PlatformProject, Component: lifecycle.Consumer,
		Reference: "ws-1 preparation", MemoryMb: 512, Node: node,
		Image: "registry.qits.example.test/qits/workspace:2026.1226.120000", RegistryLogin: pullLogin, Entrypoint: []string{"bash"},
		Command: []string{"-c", "set -u", "qits-prepare", ".claude/projects"}, User: "1000",
		Environment: map[string]string{"HOME": "/claude-home", "CLAUDE_CONFIG_DIR": "/claude-home/.claude"},
		Restart:     &nodescontrol.Restart{Policy: "no"},
		Job:         true,
		Directories: []nodescontrol.Directory{
			{Name: "dot-claude", Path: "/claude-home"},
			{Name: "sessions-00000000-0000-4000-8000-00000000000e", Path: "/workspace"},
		},
	}
}

// inDirectory is a workspace container's request whose /workspace, mirror routes and session
// subdirectories are /srv directories of its node (qits-5400, qits-5999).
func inDirectory(r nodescontrol.Request, source string) nodescontrol.Request {
	r.Volumes = nil
	var dirs []nodescontrol.Directory
	for _, d := range r.Directories {
		if d.Path != "/workspace" {
			dirs = append(dirs, d)
		}
	}
	r.Directories = append([]nodescontrol.Directory{
		{Source: source, Path: "/workspace"},
	}, dirs...)
	if strings.HasPrefix(source, "/srv/qits/") {
		r.Directories = append(r.Directories,
			nodescontrol.Directory{Source: "/srv/qits/qits-mirror/node-git", Path: "/run/qits-node", ReadOnly: true, Create: true, Cache: true},
			nodescontrol.Directory{Source: "/srv/qits/qits-workspaces/sessions-00000000-0000-4000-8000-00000000000e/.claude/projects", Path: "/claude-home/.claude/projects"},
		)
	}
	return r
}

// directoriesRequest is a container that fills or cleans up the workspaces' directories of its node
// (directoriesRequest in internal/lifecycle/directories.go).
func directoriesRequest(reference string, args ...string) nodescontrol.Request {
	return nodescontrol.Request{
		Consumer: lifecycle.Consumer, Reference: reference, MemoryMb: 1024,
		Image: "registry.qits.example.test/qits/workspace:2026.1226.120000", RegistryLogin: pullLogin, Entrypoint: []string{"bash"},
		Command: append([]string{"-c", "set -u"}, args...), User: "1000:1000",
		Restart:     &nodescontrol.Restart{Policy: "no"},
		Directories: []nodescontrol.Directory{{Source: workspacefill.Root, Path: workspacefill.Root}},
		Job:         true,
	}
}

// What the lifecycle reads of a container, and of a refusal.
var (
	closedReads    = []string{"maintenance[].node.target", "maintenance[].until", "maintenance[].reason"}
	containerReads = []string{"id", "node.target", "generation", "wanted", "state", "exitCode", "outOfMemory", "problem", "stateSince", "requestedAt"}
	problemReads   = []string{"code", "message"}
)

// nodesControlPact is the lifecycle's calls to nodes-control (qits-5341), from the copy of its golden
// masters (foreign/nodescontrol): the workspace containers, the nodes they may go to and their memory.
func nodesControlPact(t *testing.T) contracts.ConsumerPact {
	var (
		start     = contracts.OnOperation("ensureWorkspaceContainer")
		stop      = contracts.OnOperation("stopWorkspaceContainer")
		giveUp    = contracts.OnOperation("deleteWorkspaceContainer")
		setNodes  = contracts.OnOperation("putPlacementNodes")
		capacity  = contracts.OnOperation("getWorkspaceCapacity")
		watch     = contracts.OnSchedule("Lifecycle.ReconcileContainers")
		auth      = map[string]string{"Authorization": "{authorization}"}
		marshaled = func(r nodescontrol.Request) []byte {
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
	)
	// put asks for a container with request: the path names the container id param, and wantErr the
	// refusal's code ("" for a success).
	put := func(state, variant, param string, request nodescontrol.Request, wantErr string) contracts.GoldenRow {
		reads, exact := containerReads, []string{"state"}
		if wantErr != "" {
			reads, exact = problemReads, []string{"code"}
		}
		if wantErr == nodescontrol.CodeNoSpace {
			// Its absence would say that the allotment is the reason (qits-5808).
			reads = append([]string{"freeMemoryNeededMb"}, problemReads...)
		}
		return contracts.GoldenRow{Trigger: start, State: state, OperationID: "putContainer", Variant: variant, Client: nodesClient,
			RequestHeaders: auth, Body: marshaled(request), BodyType: "application/json", Consumes: reads, Exact: exact,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, _, err := nodesOf(base, op).PutContainer(ctx, op.Params[param], request)
				if p, ok := nodescontrol.AsProblem(err); ok && wantErr == nodescontrol.CodeNoSpace && p.FreeMemoryNeededMb == nil {
					return fmt.Errorf("the refusal has no freeMemoryNeededMb: %v", err)
				}
				return expect(err, wantErr, func() error {
					if c.ID != op.Params[param] || c.Node.Target == "" || c.Generation < 1 {
						return fmt.Errorf("the container reads %+v", c)
					}
					return nil
				})
			}}
	}
	// get reads one container in a state, whose state it must read as want.
	get := func(trigger contracts.Trigger, state, variant, want string) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: state, OperationID: "getContainer", Variant: variant, Client: nodesClient,
			RequestHeaders: auth, Consumes: containerReads, Exact: []string{"state"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, found, err := nodesOf(base, op).GetContainer(ctx, op.Params["container"])
				if err == nil && (!found || c.State != want) {
					err = fmt.Errorf("the container reads %v %+v, want the state %s", found, c, want)
				}
				return err
			}}
	}
	// verb is a POST start or stop, or the DELETE, refused with wantErr unless it is "".
	verb := func(trigger contracts.Trigger, state, variant, operation, wantErr string) contracts.GoldenRow {
		var reads, exact []string
		switch {
		case wantErr != "", strings.HasPrefix(state, "no such"):
			// An unknown container is told by its code, which a give-up reads as done.
			reads, exact = problemReads, []string{"code"}
		case operation != "giveUpContainer":
			reads, exact = containerReads, []string{"state"}
		}
		return contracts.GoldenRow{Trigger: trigger, State: state, OperationID: operation, Variant: variant, Client: nodesClient,
			RequestHeaders: auth, Consumes: reads, Exact: exact,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, id := nodesOf(base, op), op.Params["container"]
				var err error
				switch operation {
				case "startContainer":
					_, err = c.StartContainer(ctx, id)
				case "stopContainer":
					_, err = c.StopContainer(ctx, id)
				default:
					var found bool
					found, err = c.GiveUpContainer(ctx, id)
					if err == nil && !found && wantErr == "" && !strings.HasPrefix(state, "no such") {
						err = fmt.Errorf("the give-up of %s was answered as unknown", id)
					}
					if err == nil && found && strings.HasPrefix(state, "no such") {
						err = fmt.Errorf("the give-up of an unknown container was answered as found")
					}
				}
				return expect(err, wantErr, func() error { return nil })
			}}
	}
	// closed is a refusal that names the node in maintenance (qits-5833).
	closed := func(r contracts.GoldenRow) contracts.GoldenRow {
		r.Consumes = append(append([]string{}, r.Consumes...), closedReads...)
		return r
	}
	const (
		running      = "a running container, asked by an admin"
		stopped      = "a stopped container, asked by an admin"
		ended        = "a container that ended by itself, asked by an admin"
		failed       = "a container that failed, asked by an admin"
		unheard      = "a container that its node has not heard of, asked by an admin"
		givenUp      = "a container that was given up, asked by an admin"
		awayRunning  = "a running container on a node that is away, asked by an admin"
		awayStopped  = "a stopped container on a node that is away, asked by an admin"
		fullRunning  = "a running container on a node without free memory, asked by an admin"
		fullStopped  = "a stopped container on a node without free memory, asked by an admin"
		tooLarge     = "a node whose requests for containers are too large together, asked by an admin"
		allotted     = "a node with allotments, asked by an admin"
		noSuch       = "no such container, asked by an admin"
		withDocker   = "a node with Docker, asked by an admin"
		ofQits       = "a node with Docker, asked by a service of the project qits"
		notOfQits    = "a node with Docker, asked by a service of the project qits for a directory of another project"
		someNodes    = "nodes, asked by an admin"
		noNodes      = "no nodes, asked by an admin"
		theResources = "the resources of nodes, asked by an agent of the platform"
		maintained   = "a node in maintenance, asked by an admin"
		logs         = "a running container whose node answers for its logs, asked by an admin"
	)
	listNodes := func(trigger contracts.Trigger, state, variant string, want int) contracts.GoldenRow {
		reads := []string{"$[*].id", "$[*].target", "$[*].capabilities.docker", "$[*].allotmentsApply", "$[*].maintenance"}
		keeps := []string{"$"} // one of them has a maintenance, the others none: each as it is
		if want == 0 {
			reads, keeps = []string{"$"}, nil
		}
		return contracts.GoldenRow{Trigger: trigger, State: state, OperationID: "listNodes", Variant: variant, Client: nodesClient,
			RequestHeaders: auth, Consumes: reads, KeepsElements: keeps,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				nodes, err := nodesOf(base, op).ListNodes(ctx)
				if err == nil && (len(nodes) != want || want > 0 && (nodes[0].ID == "" || nodes[0].Target == "")) {
					err = fmt.Errorf("the nodes read %+v, want %d", nodes, want)
				}
				return err
			}}
	}
	// allotments are what this service may use of a node whose allotments apply (qits-5808).
	allotments := func(trigger contracts.Trigger, variant string) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: allotted, OperationID: "listAllotments", Variant: variant, Client: nodesClient,
			RequestHeaders: auth, Consumes: []string{"$[*].service", "$[*].applies", "$[*].percent", "$[*].allottedMb", "$[*].usedMb", "$[*].newPermanentMb"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				rows, err := nodesOf(base, op).ListAllotments(ctx, op.Params["node"])
				if err == nil && (len(rows) == 0 || rows[0].Service == "" || !rows[0].Applies || rows[0].Percent == nil || rows[0].AllottedMb == nil || rows[0].NewPermanentMb == nil) {
					err = fmt.Errorf("the allotments read %+v", rows)
				}
				return err
			}}
	}
	renewRequest := workspaceRequest("laptop")
	renewRequest.KeepOnPullFailure = true
	return nodesControl(t).Pact(t, "qits-workspaces-goservice", nil,
		// A start: the preparation container and the workspace's, on a node or refused by it.
		put(withDocker, "(the preparation container)", "container", prepareRequest("laptop"), ""),
		put(withDocker, "(a new workspace container, pinned)", "container", workspaceRequest("laptop"), ""),
		// Both with a directory of the node: only a service of the project qits gets one below /srv/qits.
		put(ofQits, "(the filling container)", "container", directoriesRequest("ws-1 filling", "qits-workspace-fill", "ws-1"), ""),
		put(ofQits, "(a new workspace container, in the directory that was filled)", "container",
			inDirectory(workspaceRequest(""), workspacefill.Directory("ws-1")), ""),
		put(notOfQits, "(a directory of another project)", "container", inDirectory(workspaceRequest(""), "/srv/other/data"), nodescontrol.CodeDirectoryRefused),
		put(running, "(the same container again, with a new token)", "container", workspaceRequest("laptop"), ""),
		put(running, "(renewing a running workspace container in place)", "container", renewRequest, ""),
		put(fullRunning, "(no node has the memory)", "other", workspaceRequest(""), nodescontrol.CodeNoSpace),
		closed(put(maintained, "(its node is in maintenance)", "other", workspaceRequest("laptop"), nodescontrol.CodeNoSpace)),
		put(tooLarge, "(its node has too many large requests)", "other", workspaceRequest(""), nodescontrol.CodeTooLarge),
		allotments(start, "(what the workspaces may use there)"),
		allotments(capacity, "(what the workspaces may use there, for the capacity)"),
		put(awayStopped, "(its node is away)", "container", workspaceRequest(""), nodescontrol.CodeNodeUnfit),
		put(givenUp, "(given up behind the workspace's back)", "container", workspaceRequest(""), nodescontrol.CodeEnded),
		get(start, unheard, "(the preparation container, waiting)", nodescontrol.StateWaiting),
		get(start, ended, "(the preparation container, ended)", nodescontrol.StateExited),
		get(start, failed, "(the preparation container, failed)", nodescontrol.StateFailed),
		contracts.GoldenRow{Trigger: start, State: logs, OperationID: "getContainerLogs", Variant: "(the preparation container's last lines)", Client: nodesClient,
			RequestHeaders: auth, Query: map[string]string{"limit": "1000"}, Consumes: []string{"lines[].text"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				page, err := nodesOf(base, op).Logs(ctx, op.Params["container"], 1000)
				if err == nil && (len(page.Lines) == 0 || page.Lines[0].Text == "") {
					err = fmt.Errorf("the logs read %+v", page)
				}
				return err
			}},
		verb(start, noSuch, "(the preparation container, already gone)", "giveUpContainer", ""),
		listNodes(start, someNodes, "(the candidates)", 3),
		listNodes(setNodes, someNodes, "(the names the list may hold)", 3),
		listNodes(setNodes, noNodes, "(no node to list)", 0),
		contracts.GoldenRow{Trigger: start, State: theResources, OperationID: "listNodeResources", Variant: "(every node: the freest first)", Client: nodesClient,
			RequestHeaders: auth, Consumes: []string{"$[*].nodeId", "$[*].target", "$[*].memory.availableBytes"},
			// A node whose report is out of date has no memory to tell: each element as it is.
			KeepsElements: []string{"$"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				res, err := nodesOf(base, op).ListResources(ctx)
				if err == nil && (len(res) == 0 || res[0].Memory == nil || res[0].Memory.AvailableBytes <= 0) {
					err = fmt.Errorf("the resources read %+v", res)
				}
				return err
			}},
		// The desk's capacity: the placement nodes, their memory, and every container that may take some.
		listNodes(capacity, someNodes, "(the placement nodes, for the capacity)", 3),
		contracts.GoldenRow{Trigger: capacity, State: theResources, OperationID: "listNodeResources", Variant: "(the free memory, for the capacity)", Client: nodesClient,
			RequestHeaders: auth, Consumes: []string{"$[*].target", "$[*].state", "$[*].memory.availableBytes", "$[*].containerMemory.freeBytes",
				"$[*].containerMemory.usableBytes", "$[*].containerMemory.limitsBytes", "$[*].containerMemory.othersBytes"},
			KeepsElements: []string{"$"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				res, err := nodesOf(base, op).ListResources(ctx)
				if err == nil && (len(res) == 0 || res[0].State != "current" || res[0].Memory == nil || res[0].Memory.AvailableBytes <= 0 ||
					res[0].ContainerMemory == nil || res[0].ContainerMemory.FreeBytes <= 0) {
					err = fmt.Errorf("the resources read %+v", res)
				}
				if err == nil {
					if balance, ok := res[0].ContainerMemory.Balance(); !ok || balance != res[0].ContainerMemory.FreeBytes {
						err = fmt.Errorf("the memory for containers reads %+v", res[0].ContainerMemory)
					}
				}
				return err
			}},
		contracts.GoldenRow{Trigger: capacity, State: running, OperationID: "listContainers", Variant: "(every consumer's, for the capacity)", Client: nodesClient,
			// Every consumer's container takes memory on its node, so the list is asked unfiltered.
			RequestHeaders: auth, Query: map[string]string{},
			Consumes: []string{"$[*].consumer", "$[*].reference", "$[*].node.target", "$[*].memoryMb", "$[*].wanted", "$[*].state",
				"$[*].memoryUsedBytes"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				list, err := nodesOf(base, op).ListContainers(ctx, "")
				if err == nil && (len(list) != 1 || list[0].MemoryMb <= 0 || list[0].MemoryUsedBytes == nil || list[0].Node.Target == "") {
					err = fmt.Errorf("the containers read %+v", list)
				}
				return err
			}},
		// Stop and give up.
		verb(stop, running, "(a running container)", "stopContainer", ""),
		verb(stop, awayRunning, "(on a node that is away)", "stopContainer", ""),
		verb(stop, noSuch, "(nodes-control does not know it)", "stopContainer", nodescontrol.CodeUnknownContainer),
		verb(stop, givenUp, "(given up already)", "stopContainer", nodescontrol.CodeEnded),
		verb(giveUp, running, "(a running container)", "giveUpContainer", ""),
		verb(giveUp, unheard, "(one its node never heard of)", "giveUpContainer", ""),
		verb(giveUp, awayRunning, "(on a node that is away)", "giveUpContainer", ""),
		verb(giveUp, noSuch, "(nodes-control does not know it)", "giveUpContainer", ""),
		// The watch: the list, a container confirmed missing, live memory resize, and a start of one that went.
		contracts.GoldenRow{Trigger: watch, State: running, OperationID: "listContainers", Variant: "(this service's containers)", Client: nodesClient,
			RequestHeaders: auth, Query: map[string]string{"consumer": lifecycle.Consumer},
			Consumes: []string{"$[*].id", "$[*].consumer", "$[*].node.target", "$[*].memoryMb", "$[*].generation", "$[*].wanted", "$[*].state",
				"$[*].exitCode", "$[*].outOfMemory", "$[*].problem", "$[*].requestedAt", "$[*].memoryInForce.memoryMb"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				list, err := nodesOf(base, op).ListContainers(ctx, lifecycle.Consumer)
				if err == nil && (len(list) != 1 || list[0].ID != op.Params["container"] || list[0].State != nodescontrol.StateRunning || list[0].EffectiveMemoryMb() <= 0) {
					err = fmt.Errorf("the containers read %+v", list)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: watch, State: running, OperationID: "putContainerMemory", Variant: "(resize a running worker container)", Client: nodesClient,
			RequestHeaders: auth, Body: []byte(`{"memoryMb":4096}`), BodyType: "application/json",
			Consumes: append([]string{"memoryMb", "memoryInForce.memoryMb"}, containerReads...), Exact: []string{"state"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := nodesOf(base, op).PutContainerMemory(ctx, op.Params["container"], 4096)
				if err == nil && (c.ID != op.Params["container"] || c.MemoryMb != 4096 || c.EffectiveMemoryMb() <= 0) {
					err = fmt.Errorf("the container reads %+v", c)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: watch, State: fullRunning, OperationID: "putContainerMemory", Variant: "(resize refused: no space)", Client: nodesClient,
			RequestHeaders: auth, Body: []byte(`{"memoryMb":8192}`), BodyType: "application/json",
			Consumes: problemReads, Exact: []string{"code"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := nodesOf(base, op).PutContainerMemory(ctx, op.Params["container"], 8192)
				return expect(err, nodescontrol.CodeNoSpace, func() error { return nil })
			}},
		contracts.GoldenRow{Trigger: watch, State: awayRunning, OperationID: "putContainerMemory", Variant: "(resize refused: node away)", Client: nodesClient,
			RequestHeaders: auth, Body: []byte(`{"memoryMb":8192}`), BodyType: "application/json",
			Consumes: problemReads, Exact: []string{"code"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := nodesOf(base, op).PutContainerMemory(ctx, op.Params["container"], 8192)
				return expect(err, nodescontrol.CodeNodeUnfit, func() error { return nil })
			}},
		contracts.GoldenRow{Trigger: watch, State: "a running container whose lower memory limit waits, asked by an admin", OperationID: "getContainer", Variant: "(lower memory limit waits)", Client: nodesClient,
			RequestHeaders: auth,
			Consumes:       append([]string{"memoryMb", "memoryInForce.memoryMb", "memoryWaits.countedMb", "memoryWaits.reason"}, containerReads...),
			Exact:          []string{"state"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, found, err := nodesOf(base, op).GetContainer(ctx, op.Params["container"])
				if err == nil && (!found || c.MemoryInForce == nil || c.MemoryWaits == nil || c.MemoryWaits.Reason == "") {
					err = fmt.Errorf("the container reads %+v", c)
				}
				return err
			}},
		get(watch, running, "(running)", nodescontrol.StateRunning),
		get(watch, stopped, "(stopped)", nodescontrol.StateStopped),
		get(watch, awayRunning, "(its node is away)", nodescontrol.StateNodeAway),
		contracts.GoldenRow{Trigger: watch, State: maintained, OperationID: "getContainer", Variant: "(stopped by the maintenance of its node)", Client: nodesClient,
			RequestHeaders: auth, Consumes: append([]string{"stoppedByMaintenance"}, containerReads...), Exact: []string{"stoppedByMaintenance", "wanted"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, found, err := nodesOf(base, op).GetContainer(ctx, op.Params["container"])
				if err == nil && (!found || !c.StoppedByMaintenance) {
					err = fmt.Errorf("the container reads %v %+v, want one that a maintenance has stopped", found, c)
				}
				return err
			}},
		contracts.GoldenRow{Trigger: watch, State: noSuch, OperationID: "getContainer", Variant: "(missing)", Client: nodesClient,
			RequestHeaders: auth, Consumes: problemReads, Exact: []string{"code"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, found, err := nodesOf(base, op).GetContainer(ctx, op.Params["container"])
				if err == nil && found {
					err = fmt.Errorf("an unknown container was found")
				}
				return err
			}},
		verb(watch, ended, "(gone: started once more)", "startContainer", ""),
		verb(watch, stopped, "(gone: started once more, stopped)", "startContainer", ""),
		verb(watch, fullStopped, "(gone: no node has the memory now)", "startContainer", nodescontrol.CodeNoSpace),
		closed(verb(watch, maintained, "(gone: its node is in maintenance)", "startContainer", nodescontrol.CodeNoSpace)),
		verb(watch, noSuch, "(gone: nodes-control does not know it)", "startContainer", nodescontrol.CodeUnknownContainer),
	)
}

// nodesControl are nodes-control's golden masters, the committed copy.
func nodesControl(t *testing.T) *contracts.GoldenMasters {
	return contracts.MustReadGoldenMasters(t, nodescontrolgm.FS, "nodes-control-goservice")
}

// expect is nil when err is the refusal with code want, or when want is "" and err is nil and ok is.
func expect(err error, want string, ok func() error) error {
	switch {
	case want == "" && err != nil:
		return err
	case want == "":
		return ok()
	case err == nil:
		return fmt.Errorf("the call succeeded, want the refusal %s", want)
	case !nodescontrol.Is(err, want):
		return fmt.Errorf("the call failed with %v, want the refusal %s", err, want)
	}
	return nil
}

// credentialVolumesPact is the credential volume of each target, and what it keeps for its releases and
// its node, read from qits-system's target list (qits-5341): its own client, since the leases library's
// targets carry neither.
func credentialVolumesPact(t *testing.T) contracts.ConsumerPact {
	system := contracts.MustReadGoldenMasters(t, systemgoldenmasters.FS, "qits-system-goservice")
	reserves := func(trigger contracts.Trigger) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: "a target with a release lease", OperationID: "listTargets",
			Variant: "(the release budgets, node reserves and git mirrors)", Client: targetsClient,
			Consumes: []string{"$[*].id", "$[*].name", "$[*].releaseMemory.total", "$[*].memory.nodeMemoryReserveBytes", "$[*].gitMirror"},
			// Not memory.memoryMaxBytes: qits-system records it null in every state, so no pact can bind
			// it; without it the start and the capacity take the whole release budget off the free memory.
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := (&lifecycle.TargetVolumeClient{URL: base, HTTP: http.DefaultClient}).TargetReserves(ctx)
				if err == nil && (len(got) == 0 || got[0].Name == "" || got[0].ReleaseMb <= 0 || got[0].NodeReserveBytes <= 0) {
					err = fmt.Errorf("the reserves read %+v", got)
				}
				return err
			}}
	}
	return system.Pact(t, "qits-workspaces-goservice", nil, reserves(contracts.OnOperation("ensureWorkspaceContainer")),
		reserves(contracts.OnOperation("getWorkspaceCapacity")), contracts.GoldenRow{
			Trigger: contracts.OnOperation("ensureWorkspaceContainer"), State: "a declared target", OperationID: "listTargets",
			Variant: "(the credential volumes)", Client: targetsClient,
			Consumes: []string{"$[*].id", "$[*].credentialVolume"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := (&lifecycle.TargetVolumeClient{URL: base, HTTP: http.DefaultClient}).CredentialVolumes(ctx)
				if err == nil && got[op.Params["targetId"]] == "" {
					err = fmt.Errorf("the credential volumes read %v", got)
				}
				return err
			},
		})
}
