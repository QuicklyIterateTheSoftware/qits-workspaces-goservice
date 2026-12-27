package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// UseDaemons wires the daemons' control sockets (qits-3342) into the
// lifecycle: the registry answers which daemons are connected, the daemon
// client answers cleanup checks, and every daemon's connect, provisioning
// frames and disconnect reach the lifecycle. Call it before the server
// serves.
func (s *Service) UseDaemons(h *daemonhost.Host) {
	w := DaemonWire{Host: h, Activity: func(rowID int64) *string {
		if s.AgentActivity == nil {
			return nil
		}
		return s.AgentActivity(rowID)
	}}
	s.Registry, s.AgentDaemons = w, w
	h.Registry.Listen(daemonListener{s})
}

// DaemonWire is Registry and AgentDaemons over daemonhost. Activity, when
// set, is a row's agents' activity (the agent machinery's, qits-3344).
type DaemonWire struct {
	Host     *daemonhost.Host
	Activity func(rowID int64) *string
}

func (w DaemonWire) Connected(rowID int64) bool { return w.Host.Registry.Live(rowID) }

func (w DaemonWire) Drop(rowID int64) { w.Host.Registry.Drop(rowID) }

func (w DaemonWire) Info(rowID int64) (DaemonInfo, bool) {
	i, ok := w.Host.Registry.Lookup(rowID)
	if !ok {
		return DaemonInfo{}, false
	}
	return w.info(i), true
}

func (w DaemonWire) All() []DaemonInfo {
	all := w.Host.Registry.All()
	out := make([]DaemonInfo, len(all))
	for k, i := range all {
		out[k] = w.info(i)
	}
	return out
}

// info is what the lifecycle reads of a connected daemon. Its agents'
// activity comes from AgentActivity frames, the agent machinery's (qits-3344).
func (w DaemonWire) info(i daemonhost.Info) DaemonInfo {
	d := daemonInfo(i)
	if w.Activity != nil {
		d.Activity = w.Activity(i.WorkspaceID)
	}
	return d
}

func daemonInfo(i daemonhost.Info) DaemonInfo {
	return DaemonInfo{RowID: i.WorkspaceID, ConnectedAt: i.ConnectedAt, Version: i.DaemonVersion, BuildTime: i.DaemonBuildTime}
}

// noSuchEndpoint is the message of a daemon that has no such route.
const noSuchEndpoint = "No such endpoint"

// CleanupCheck asks the daemon about an agent's worktrees
// (GET agent-worktrees/<agent>/cleanup-check), as Java's
// DaemonAgentClient.cleanupCheck does.
func (w DaemonWire) CleanupCheck(ctx context.Context, rowID int64, agentID string, whole bool) CleanupAnswer {
	id, err := uuid.Parse(agentID)
	if err != nil {
		return CleanupAnswer{Detail: "the agent id is not a UUID"}
	}
	if !w.Host.Client.Reachable(rowID) {
		return CleanupAnswer{Detail: "the daemon is not connected"}
	}
	a, err := w.Host.Client.Do(ctx, rowID, daemonhost.Request{Method: http.MethodGet,
		Path: daemonhost.AgentPath(id, daemonhost.VerbCleanupCheck), Query: url.Values{"whole": {strconv.FormatBool(whole)}}})
	var unread *daemonhost.Unread
	if errors.As(err, &unread) {
		return CleanupAnswer{Detail: err.Error()}
	}
	if err != nil || a == nil {
		return CleanupAnswer{Detail: "the daemon did not answer"}
	}
	return cleanupAnswerOf(a.Status, a.Body)
}

// cleanupAnswerOf reads a cleanup check's answer: a 404 that says the daemon
// holds nothing of the agent (daemonhost.AgentGone) is an unknown agent; anything else but a 200 that
// is a check reads as unreachable, with what happened.
func cleanupAnswerOf(status int, body []byte) CleanupAnswer {
	if daemonhost.AgentGone(&daemonhost.Answer{Status: status, Body: body}) {
		return CleanupAnswer{UnknownAgent: true, Detail: "the daemon does not know the agent"}
	}
	if status == http.StatusNotFound {
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &e) == nil && e.Message == noSuchEndpoint {
			return CleanupAnswer{Detail: "the daemon has no cleanup check (404 No such endpoint)"}
		}
	}
	if status != http.StatusOK {
		return CleanupAnswer{Detail: "the daemon answered " + strconv.Itoa(status)}
	}
	var c struct {
		Clean    *bool    `json:"clean"`
		Busy     bool     `json:"busy"`
		Whole    bool     `json:"whole"`
		Dirty    []string `json:"dirty"`
		Unpushed []struct {
			Repository string `json:"repository"`
			Branch     string `json:"branch"`
			Commits    int    `json:"commits"`
		} `json:"unpushed"`
	}
	if json.Unmarshal(body, &c) != nil || c.Clean == nil {
		return CleanupAnswer{Detail: "the daemon's answer is no cleanup check"}
	}
	check := CleanupCheck{Clean: *c.Clean, Busy: c.Busy, Whole: c.Whole, Dirty: c.Dirty}
	for _, u := range c.Unpushed {
		check.Unpushed = append(check.Unpushed, Unpushed{Repository: truncate(u.Repository), Branch: truncate(u.Branch), Commits: u.Commits})
	}
	return CleanupAnswer{Found: true, Check: check}
}

// daemonListener hears the control sockets for the lifecycle. It runs on the
// socket's read goroutine and only hands on.
type daemonListener struct{ s *Service }

func (l daemonListener) DaemonConnected(i daemonhost.Info) {
	l.s.DaemonConnected(i.WorkspaceID, i.DaemonVersion)
}

func (l daemonListener) DaemonDisconnected(id int64) { l.s.DaemonDisconnected(id) }

// DaemonFrame hands on the provisioning frames, as Java's registry does: the
// output of the daemon's self-clone line by line, and its result.
func (l daemonListener) DaemonFrame(id int64, m daemonproto.Message) {
	switch m := m.(type) {
	case daemonproto.CommandChunk:
		if daemonproto.V(m.CorrelationID) != daemonproto.ProvisionCorrelationID {
			return
		}
		for _, line := range strings.Split(daemonproto.V(m.Text), "\n") {
			if line != "" {
				l.s.ProvisionLine(id, truncate(line))
			}
		}
	case daemonproto.Provisioned:
		l.s.Provisioned(id, true, "")
	case daemonproto.ProvisionFailed:
		l.s.Provisioned(id, false, truncate(daemonproto.V(m.Message)))
	}
}
