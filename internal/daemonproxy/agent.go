package daemonproxy

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/leader"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refusal"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// AgentPrefix is the agent proxy's path: /workspaces/agent/<agent id>/….
const AgentPrefix = "/workspaces/agent/"

// Request body caps matching qits-workspace-godaemon's capture HTML and pitch endpoints (qits-6095).
const (
	maxImageHTMLBodyBytes  int64 = 6*(4<<20) + (64 << 10)
	maxImagePitchBodyBytes int64 = 32 << 20
)

var (
	agentImageIDPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\.(png|jpg)$`)
	pitchVersionPattern = regexp.MustCompile(`^[1-9][0-9]*$`)
)

// kind is what a sub-path of the agent proxy asks for.
type kind int

const (
	kindTerminal        kind = iota // WS terminal: the running command's terminal
	kindTUI                         // WS tui: per-viewer qits agents open --web <agentId> in a server PTY
	kindChat                        // WS chat: the running command's chat
	kindAudio                       // WS audio: the running agent's local audio bridge
	kindLog                         // log: any command's log, on a live workspace
	kindWorktree                    // files[/…], detection, component-map: the agent's worktree
	kindRefine                      // prompt-refinements: the container's harness rewrites a draft
	kindImage                       // GET, POST images: list or paste an image for the agent
	kindImageItem                   // GET images/<id>: read one stored image of the agent
	kindImageHTML                   // GET, PUT images/<id>/html: read or store capture HTML for an image
	kindImagePitches                // POST images/<id>/pitches: create a versioned pitch for an image
	kindImagePitchImage             // GET images/<id>/pitches/<version>/image: read pitch PNG bytes
	kindImagePitchHTML              // GET images/<id>/pitches/<version>/html: read pitch HTML bytes
)

func (k kind) webSocket() bool {
	return k == kindTerminal || k == kindTUI || k == kindChat || k == kindAudio
}

func (k kind) needsRunning() bool {
	return k == kindTerminal || k == kindTUI || k == kindChat || k == kindAudio
}

func (k kind) isImageRoute() bool {
	return k == kindImage || k == kindImageItem || k == kindImageHTML ||
		k == kindImagePitches || k == kindImagePitchImage || k == kindImagePitchHTML
}

func validImageID(id string) bool {
	return agentImageIDPattern.MatchString(id)
}

func validPitchVersion(v string) bool {
	if v == "latest" {
		return true
	}
	if !pitchVersionPattern.MatchString(v) {
		return false
	}
	n, err := strconv.Atoi(v)
	return err == nil && n > 0
}

// targetOf is the route a sub-path names, or false. The WebSocket routes are upgrades only, the
// others never.
func targetOf(rest string, upgrade bool) (kind, bool) {
	switch rest {
	case "terminal":
		return kindTerminal, upgrade
	case "tui":
		return kindTUI, upgrade
	case "chat":
		return kindChat, upgrade
	case "audio":
		return kindAudio, upgrade
	case "log":
		return kindLog, !upgrade
	case "files", "detection", "component-map":
		return kindWorktree, !upgrade
	case "prompt-refinements":
		return kindRefine, !upgrade
	case "images":
		return kindImage, !upgrade
	}
	if !upgrade && strings.HasPrefix(rest, "files/") && cleanSegments(rest) {
		return kindWorktree, true
	}
	if !upgrade && strings.HasPrefix(rest, "images/") && cleanSegments(rest) {
		parts := strings.Split(strings.TrimPrefix(rest, "images/"), "/")
		if len(parts) == 0 || !validImageID(parts[0]) {
			return 0, false
		}
		switch len(parts) {
		case 1:
			return kindImageItem, true
		case 2:
			switch parts[1] {
			case "html":
				return kindImageHTML, true
			case "pitches":
				return kindImagePitches, true
			}
		case 4:
			if parts[1] == "pitches" && validPitchVersion(parts[2]) {
				switch parts[3] {
				case "image":
					return kindImagePitchImage, true
				case "html":
					return kindImagePitchHTML, true
				}
			}
		}
	}
	return 0, false
}

// cleanSegments reports whether no segment of an escaped path is ".", ".." or empty once
// unescaped, so a worktree path cannot climb out of the agent's own worktree.
func cleanSegments(escaped string) bool {
	for _, s := range strings.Split(escaped, "/") {
		u, err := url.PathUnescape(s)
		if err != nil || u == "" || u == "." || u == ".." || strings.ContainsAny(u, "/\\") {
			return false
		}
	}
	return true
}

// Agent serves /workspaces/agent/<agent id>/… (AgentProxyRoute), behind the route's role check.
//
// The sub-paths map onto the daemon of the workspace the agent is placed in now:
//   - WS terminal, WS chat: terminal/commands/<command>, chat/commands/<command>; RUNNING only
//   - WS tui: per-viewer `qits agents open --web <agent>` in a server PTY; RUNNING only
//   - WS audio: audio/agent-worktrees/<agent>; RUNNING only
//   - log: commands/<command>/log, any command of the agent
//   - files[/…], detection, component-map: agent-worktrees/<agent>/…
//   - prompt-refinements: prompt-refinements
//   - GET, POST images; GET images/<id>; GET, PUT images/<id>/html; POST images/<id>/pitches;
//     GET images/<id>/pitches/<version>/(image|html): agent-worktrees/<agent>/images[…]
//     (writes for those who may open the terminal; GET also for the desk on platform agents)
//
// qits:system, qits:admin and qits:admin-agent reach every agent. A qits:agent caller reaches its
// own agent (its subject is the agent's token subject). qits:desk and qits:desk-admin read the
// GET routes of every agent, and open no WebSocket. An ad-hoc agent opens only for its leader,
// qits:system and itself.
func (p *Proxies) Agent() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.EscapedPath(), AgentPrefix)
		first, sub, _ := strings.Cut(rest, "/")
		agentID, err := uuid.Parse(first)
		if err != nil || len(first) != 36 {
			respond(w, http.StatusNotFound, msgNoAgent)
			return
		}
		upgrade := isUpgrade(r)
		k, ok := targetOf(sub, upgrade)
		if !ok {
			respond(w, http.StatusNotFound, msgNoRoute)
			return
		}
		switch k {
		case kindImage:
			if r.Method != http.MethodGet && r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
				respond(w, http.StatusMethodNotAllowed, msgMethod)
				return
			}
		case kindImageItem, kindImagePitchImage, kindImagePitchHTML:
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				respond(w, http.StatusMethodNotAllowed, msgMethod)
				return
			}
		case kindImageHTML:
			if r.Method != http.MethodGet && r.Method != http.MethodPut {
				w.Header().Set("Allow", http.MethodGet+", "+http.MethodPut)
				respond(w, http.StatusMethodNotAllowed, msgMethod)
				return
			}
		case kindImagePitches:
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				respond(w, http.StatusMethodNotAllowed, msgMethod)
				return
			}
		}
		claims := auth.ClaimsFrom(r.Context())
		if claims == nil {
			refusal.Refuse(r, p.log, "the proxy: "+msgAuthRequired)
			respond(w, http.StatusUnauthorized, msgAuthRequired)
			return
		}
		anyAgent := hasAny(claims, anyRoles)
		if !anyAgent && !claims.HasRole(auth.RoleAgent) && !hasAny(claims, deskRoles) {
			p.refuse(w, r, http.StatusForbidden, msgAgentNotYours, claims, "agent", agentID)
			return
		}
		deskMayRead := hasAny(claims, deskRoles) && !k.webSocket() && r.Method == http.MethodGet
		subject := ""
		if claims.HasRole(auth.RoleAgent) {
			subject = claims.Subject
		}
		agent, err := p.queries.GetAgent(r.Context(), agentID)
		switch {
		case errors.Is(err, pgx.ErrNoRows) || (err == nil && agent.State == apigen.AgentStateRemoved.String()):
			respond(w, http.StatusNotFound, msgNoAgent)
			return
		case err != nil:
			p.log.Warn("agent proxy lookup failed", "agent", agentID, "error", err)
			respond(w, http.StatusBadGateway, msgAgentLookup)
			return
		}
		if agent.Kind == apigen.AgentKindAdhoc.String() {
			// Its machine is a person's: that person, the platform and the agent itself only.
			anyAgent, deskMayRead = leader.Platform(claims), false
			if agent.WorkspaceID != nil {
				row, err := p.queries.GetWorkspace(r.Context(), *agent.WorkspaceID)
				if err != nil {
					p.log.Warn("agent proxy lookup failed", "agent", agentID, "error", err)
					respond(w, http.StatusBadGateway, msgAgentLookup)
					return
				}
				anyAgent = anyAgent || leader.Leads(claims, row)
			}
		}
		if !anyAgent {
			own := strings.TrimSpace(subject) != "" && agent.CommissionedTokenSubject != nil &&
				subject == *agent.CommissionedTokenSubject
			if !own && !deskMayRead {
				msg := msgAgentNotYours
				if agent.Kind == apigen.AgentKindAdhoc.String() {
					msg = msgLeaderOnly
				}
				p.refuse(w, r, http.StatusForbidden, msg, claims, "agent", agentID)
				return
			}
		}
		p.place(w, r, agent, k, sub)
	})
}

// place answers 409 for an agent that is not placed or not running as the route needs, else
// forwards to the daemon path the route maps to.
func (p *Proxies) place(w http.ResponseWriter, r *http.Request, agent store.AgentWorktree, k kind, sub string) {
	running := agent.RunState == apigen.AgentRunStateRunning.String()
	if k.needsRunning() && !running && agent.RunState != apigen.AgentRunStateQueued.String() {
		notRunning(w, agent)
		return
	}
	if agent.WorkspaceID == nil {
		respond(w, http.StatusConflict, msgWaiting)
		return
	}
	if (k.needsRunning() && !running) ||
		(k != kindWorktree && !k.isImageRoute() && k != kindRefine && agent.CommandID == nil) {
		notRunning(w, agent)
		return
	}
	if k == kindTUI {
		p.serveTUI(w, r, agent)
		return
	}
	base := daemonhost.ContainerBase(*agent.WorkspaceID)
	command := ""
	if agent.CommandID != nil {
		command = url.PathEscape(*agent.CommandID)
	}
	var path string
	var opts forwardOptions
	switch k {
	case kindTerminal:
		path = base + "terminal/commands/" + command
	case kindChat:
		path = base + "chat/commands/" + command
	case kindAudio:
		path = base + "audio/agent-worktrees/" + agent.ID.String()
	case kindLog:
		path = base + "commands/" + command + "/log"
	case kindWorktree, kindImage, kindImageItem:
		path = base + "agent-worktrees/" + agent.ID.String() + "/" + sub
	case kindImageHTML:
		path = base + "agent-worktrees/" + agent.ID.String() + "/" + sub
		if r.Method == http.MethodPut {
			opts.maxBodyBytes = maxImageHTMLBodyBytes
		} else if r.Method == http.MethodGet {
			opts.sandboxHTML = true
		}
	case kindImagePitches:
		path = base + "agent-worktrees/" + agent.ID.String() + "/" + sub
		opts.maxBodyBytes = maxImagePitchBodyBytes
		if parts := strings.Split(strings.TrimPrefix(sub, "images/"), "/"); len(parts) == 2 {
			opts.onPitchCreated = &pitchEventTarget{
				agentID: agent.ID.String(),
				imageID: parts[0],
			}
		}
	case kindImagePitchImage:
		path = base + "agent-worktrees/" + agent.ID.String() + "/" + sub
		opts.nosniffAsset = true
	case kindImagePitchHTML:
		path = base + "agent-worktrees/" + agent.ID.String() + "/" + sub
		opts.sandboxHTML = true
	case kindRefine:
		path = base + "prompt-refinements"
	}
	unescaped, err := url.PathUnescape(path)
	if err != nil {
		respond(w, http.StatusNotFound, msgNoRoute)
		return
	}
	p.forwardMapped(w, r, *agent.WorkspaceID, agent.Kind == apigen.AgentKindAdhoc.String(), unescaped, path, opts)
}

func notRunning(w http.ResponseWriter, agent store.AgentWorktree) {
	respond(w, http.StatusConflict, "The agent has no running session (runState "+agent.RunState+")")
}
