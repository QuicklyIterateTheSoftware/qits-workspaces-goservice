package agents

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The per-agent calls into a workspace daemon, as Java's DaemonAgentClient
// makes them, over daemonhost.Client (the tunnel). Every answer is read as
// untrusted: bounded by the client, decoded into fixed shapes.

type outcome = daemonhost.Outcome

const (
	outcomeOK           = daemonhost.OutcomeOK
	outcomeUnreachable  = daemonhost.OutcomeUnreachable
	outcomeUnknownAgent = daemonhost.OutcomeUnknownAgent
	outcomeRefused      = daemonhost.OutcomeRefused
	outcomeBusy         = daemonhost.OutcomeBusy
)

// The start's fixed fields (DaemonAgentClient.SURFACE and MODE).
const (
	startSurface = "ticket.dispatch"
	startMode    = "INTERACTIVE"
	// sessionMissing is a restorable start's 409 error: the daemon lost the
	// session.
	sessionMissing = "session-missing"
	noSuchEndpoint = "No such endpoint"
	noInterrupt    = "This workspace's daemon cannot interrupt; recreate the container."
)

// StartRequest is the body of POST agent-worktrees (Java DaemonAgentClient.startBody).
type StartRequest struct {
	AgentID       string            `json:"agentId"`
	Standing      bool              `json:"standing,omitempty"`
	Adhoc         bool              `json:"adhoc,omitempty"`
	WorkID        string            `json:"workId,omitempty"`
	EntityID      *string           `json:"entityId,omitempty"`
	WrapperBranch string            `json:"wrapperBranch,omitempty"`
	Harness       string            `json:"harness"`
	Env           map[string]string `json:"env"`
	// Projects are the slugs of the other projects the agent needs a worktree in (held_items.go). A daemon
	// that does not know the field ignores it.
	Projects []string `json:"projects,omitempty"`
	// Project is the slug of the project in whose checkout a refinement session starts (roomProject). A
	// daemon that does not know the field starts it in the workspace's own.
	Project   string  `json:"project,omitempty"`
	Surface   string  `json:"surface,omitempty"`
	Mode      string  `json:"mode"`
	SessionID *string `json:"sessionId,omitempty"`
	// NewSession begins an empty session, never one the daemon remembers (new_session.go). SessionID is nil then.
	NewSession  bool    `json:"newSession,omitempty"`
	Restorable  bool    `json:"restorable,omitempty"`
	Instruction *string `json:"instruction,omitempty"`
	// InstructionID makes Instruction a message with an id (message.go).
	InstructionID *string `json:"instructionId,omitempty"`
	// SessionName is what the session of an ad-hoc agent or a worker is called (session_name.go).
	SessionName *string `json:"sessionName,omitempty"`
	// EntityFacts are sent only when the agent knows any of its item's facts, as Java sends them.
	*EntityFacts
	BlockSource *string      `json:"blockSource,omitempty"`
	AgentConfig *AgentConfig `json:"agentConfig,omitempty"`
	// AgyTermsAccepted has the daemon answer what Antigravity asks at its first start on a node. A daemon that does
	// not know the field writes nothing.
	AgyTermsAccepted bool `json:"agyTermsAccepted,omitempty"`
}

// EntityFacts are an agent's item's title, status and block (Java EntityFacts).
type EntityFacts struct {
	EntityTitle   *string `json:"entityTitle"`
	EntityStatus  *string `json:"entityStatus"`
	EntityBlocked bool    `json:"entityBlocked"`
}

// FactsOf is Java factsOf: nil when none of the facts is known.
func FactsOf(title, status *string, blocked *bool) *EntityFacts {
	if title == nil && status == nil && blocked == nil {
		return nil
	}
	return &EntityFacts{EntityTitle: title, EntityStatus: status, EntityBlocked: blocked != nil && *blocked}
}

// AgentConfig is the agent-config repository a start names.
type AgentConfig struct {
	RepositoryID   string `json:"repositoryId"`
	RepositoryPath string `json:"repositoryPath"`
}

// started is the daemon's answer to a start.
type started struct {
	outcome outcome
	// unread: the daemon took the start and its answer could not be read, so
	// the harness may run. The outcome is then outcomeUnreachable.
	unread       bool
	detail       string
	commandID    *string
	sessionID    *string
	resumed      bool
	resumedKnown bool
	launched     bool
	// instructionState is what became of an instruction with an id: "" from a daemon that knows none.
	instructionState string
	// missing are requested projects that the daemon could not make worktrees for yet (qits-5735).
	missing []missingProject
}

func (s *Service) call(ctx context.Context, rowID int64, method, path string, query url.Values, body any) (*daemonhost.Answer, error) {
	if s.Daemon == nil {
		return nil, daemonhost.ErrNoTunnel
	}
	return s.Daemon.Do(ctx, rowID, daemonhost.Request{Method: method, Path: path, Query: query, Body: body})
}

// syncMemory brings the project's memory files to the workspace, for a harness reads its index when a
// session starts (qits-5408). The start never depends on it: a later sync does what this one did not.
func (s *Service) syncMemory(ctx context.Context, rowID int64, agent string) {
	if s.Memory == nil {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, memoryWait)
	defer cancel()
	if err := s.Memory.Sync(bounded, rowID); err != nil && ctx.Err() == nil {
		s.log().Warn("could not sync the project's memory files before an agent's start; it starts with those its workspace has",
			"workspace", rowID, "agent", agent, "error", err)
	}
}

// startOnDaemon starts (or attaches to) the agent's harness.
func (s *Service) startOnDaemon(ctx context.Context, rowID int64, req StartRequest) started {
	s.syncMemory(ctx, rowID, req.AgentID)
	id, _ := uuid.Parse(req.AgentID)
	restorable := req.Harness == "CLAUDE" && !req.NewSession && req.SessionID != nil && s.Sessions != nil &&
		s.Sessions.Holds(ctx, id, *req.SessionID)
	req.Restorable = restorable
	a, err := s.call(ctx, rowID, http.MethodPost, daemonhost.AgentWorktrees, nil, req)
	if restorable && err == nil && a.Status == http.StatusConflict && errorOf(a.Body) == sessionMissing {
		ok, detail := s.Sessions.Restore(ctx, rowID, id, *req.SessionID)
		if ok {
			s.log().Info("a daemon had lost an agent's session; restored it from the transcript store",
				"workspace", rowID, "agent", req.AgentID, "detail", detail)
		} else {
			s.log().Warn("a daemon has lost an agent's session and it could not be restored; the agent starts a new session",
				"workspace", rowID, "agent", req.AgentID, "detail", detail)
		}
		req.Restorable = false
		a, err = s.call(ctx, rowID, http.MethodPost, daemonhost.AgentWorktrees, nil, req)
	}
	if err != nil || a == nil {
		if err == daemonhost.ErrNoTunnel {
			return started{outcome: outcomeUnreachable, detail: "the daemon is not connected"}
		}
		var unread *daemonhost.Unread
		if errors.As(err, &unread) {
			if unread.Status >= 400 && unread.Status < 500 {
				return started{outcome: outcomeRefused, detail: err.Error()}
			}
			return started{outcome: outcomeUnreachable, unread: unread.Done(), detail: err.Error()}
		}
		return started{outcome: outcomeUnreachable, detail: "the daemon did not answer"}
	}
	body := cut(string(a.Body), 2000)
	if a.Status == http.StatusConflict {
		return started{outcome: outcomeRefused, detail: body}
	}
	if a.Status < 200 || a.Status >= 300 {
		if a.Status == http.StatusServiceUnavailable {
			s.log().Info("a daemon refused to start an agent", "workspace", rowID, "agent", req.AgentID, "status", a.Status, "detail", cut(body, 500))
			return started{outcome: outcomeUnreachable, detail: body}
		}
		s.log().Warn("a daemon refused to start an agent; check the workspace daemon log and agent configuration",
			"workspace", rowID, "agent", req.AgentID, "status", a.Status, "detail", cut(body, 500))
		if a.Status >= 500 {
			return started{outcome: outcomeUnreachable, detail: body}
		}
		return started{outcome: outcomeRefused, detail: body}
	}
	var out struct {
		CommandID *string `json:"commandId"`
		SessionID *string `json:"sessionId"`
		Resumed   *bool   `json:"resumed"`
		Launched  *bool   `json:"launched"`
		// InstructionState is any, so that a wrong one does not lose the rest.
		InstructionState any              `json:"instructionState"`
		Missing          []missingProject `json:"missing"`
	}
	if err := json.Unmarshal(a.Body, &out); err != nil {
		return started{outcome: outcomeUnreachable, unread: true,
			detail: "the daemon's answer " + itoa(int64(a.Status)) + " to the start could not be read: " + err.Error()}
	}
	state, _ := out.InstructionState.(string)
	return started{outcome: outcomeOK, instructionState: messageState(state), commandID: nonBlank(out.CommandID), sessionID: nonBlank(out.SessionID),
		resumed: out.Resumed != nil && *out.Resumed, resumedKnown: out.Resumed != nil, launched: out.Launched == nil || *out.Launched, missing: out.Missing}
}

func nonBlank(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	v := cut(*s, 200)
	return &v
}

// errorOf is the "error" member of a JSON answer.
func errorOf(body []byte) string {
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error
}

func messageOf(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Message
}

func (s *Service) simple(ctx context.Context, rowID int64, method string, id uuid.UUID, verb string, body any) outcome {
	return daemonhost.OutcomeOf(s.agentCall(ctx, rowID, method, id, verb, body))
}

// agentCall is one call about an agent; what went wrong at the daemon is logged.
func (s *Service) agentCall(ctx context.Context, rowID int64, method string, id uuid.UUID, verb string, body any) (*daemonhost.Answer, error) {
	a, err := s.call(ctx, rowID, method, daemonhost.AgentPath(id, verb), nil, body)
	if a != nil && daemonhost.OutcomeOf(a, err) == outcomeUnreachable {
		s.log().Warn("a daemon failed an agent call", "workspace", rowID, "agent", id, "verb", verb, "status", a.Status)
	}
	var unread *daemonhost.Unread
	if errors.As(err, &unread) {
		s.log().Warn("only the status of a daemon's answer was read", "workspace", rowID, "agent", id, "verb", verb, "error", err)
	}
	return a, err
}

// turn says text to the agent's harness with no id: /compact, whose fate nobody asks for.
func (s *Service) turn(ctx context.Context, rowID int64, id uuid.UUID, text string) outcome {
	if strings.TrimSpace(text) == "" {
		return outcomeRefused
	}
	return s.simple(ctx, rowID, http.MethodPost, id, daemonhost.VerbTurn, map[string]string{"text": text})
}

// yieldOn stops the agent's harness and keeps its worktree.
func (s *Service) yieldOn(ctx context.Context, rowID int64, id uuid.UUID) outcome {
	return s.simple(ctx, rowID, http.MethodPost, id, daemonhost.VerbYield, map[string]any{})
}

// entity tells the harness its item's facts.
func (s *Service) entity(ctx context.Context, rowID int64, id uuid.UUID, title, status *string, blocked bool, blockSource *string) outcome {
	body := map[string]any{"title": title, "status": status, "blocked": blocked}
	if blockSource != nil {
		body["blockSource"] = *blockSource
	}
	return s.simple(ctx, rowID, http.MethodPost, id, daemonhost.VerbEntity, body)
}

// interruptOn sends ESC to the agent's harness: the outcome and, when
// refused, why.
func (s *Service) interruptOn(ctx context.Context, rowID int64, id uuid.UUID) (outcome, string) {
	a, err := s.call(ctx, rowID, http.MethodPost, daemonhost.AgentPath(id, daemonhost.VerbInterrupt), nil, map[string]any{})
	if err != nil && daemonhost.OutcomeOf(a, err) == outcomeOK {
		return outcomeOK, ""
	}
	if err != nil || a == nil {
		return outcomeUnreachable, "the daemon did not answer"
	}
	switch {
	case a.Status >= 200 && a.Status < 300:
		return outcomeOK, ""
	case a.Status == http.StatusNotFound && messageOf(a.Body) == noSuchEndpoint:
		return outcomeRefused, noInterrupt
	case daemonhost.UnknownAgent(a):
		return outcomeUnknownAgent, "the daemon does not know the agent"
	case a.Status == http.StatusConflict:
		if e := strings.TrimSpace(errorOf(a.Body)); e != "" {
			return outcomeRefused, cut(e, 500)
		}
		return outcomeRefused, "The daemon refused the interrupt."
	}
	return outcomeUnreachable, "the daemon answered " + itoa(int64(a.Status))
}

// removeOn removes the agent's worktrees; a 409 that says the harness is
// busy is outcomeBusy. outcomeUnknownAgent is an agent the daemon holds
// nothing of; one it has only not started may have worktrees, so its removal
// is unanswered. whole is as for checkCleanup.
func (s *Service) removeOn(ctx context.Context, rowID int64, id uuid.UUID, force bool, whole *bool) outcome {
	q := wholeQuery(whole)
	if force {
		q = url.Values{"force": {"true"}}
	}
	a, err := s.call(ctx, rowID, http.MethodDelete, daemonhost.AgentPath(id, ""), q, nil)
	o := daemonhost.OutcomeOf(a, err)
	if o == outcomeRefused && a.Status == http.StatusConflict {
		if c, ok := cleanupCheckOf(a.Body); ok && c.busy {
			return outcomeBusy
		}
	}
	if o == outcomeUnknownAgent && !daemonhost.AgentGone(a) {
		return outcomeUnreachable
	}
	return o
}

// cleanupCheck is a daemon's account of an agent's worktrees.
type cleanupCheck struct {
	clean, delivered, busy bool
	whole                  bool // for all of the workspace
	cut                    bool // it had more entries than were read
	dirty                  []string
	unpushed, inRelease    []leftover
}

type leftover struct {
	repository string
	branch     *string
	commits    int
	worktree   string // that has the branch checked out, "" when the daemon names none
}

type cleanupAnswer struct {
	found, unknownAgent bool
	// unread: the daemon answered, but not a check that could be read.
	unread bool
	detail string
	check  cleanupCheck
	// shared: the check has only what is the worker's own in a workspace that others go on in (qits-5553).
	shared bool
}

// wholeQuery tells a daemon what is known of the workspace; one from before qits-5499 ignores it.
func wholeQuery(whole *bool) url.Values {
	if whole == nil {
		return nil
	}
	return url.Values{"whole": {strconv.FormatBool(*whole)}}
}

// endsWith tells the daemon that the workspace ends with the agent, when no other agent of it is left here. The
// daemon tells by its agent directories, where one can be that this service forgot (qits-5499). nil leaves it to the
// daemon: others are left, or the workspace stays without agents.
func (s *Service) endsWith(ctx context.Context, a store.AgentWorktree) *bool {
	if a.WorkspaceID == nil {
		return nil
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil || w == nil || w.ProjectAgents {
		return nil
	}
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
	if err != nil || slices.ContainsFunc(live, func(o store.AgentWorktree) bool { return o.ID != a.ID && mayHoldWorktree(o, w.ID) }) {
		return nil
	}
	return ptr(true)
}

// checkCleanup asks the daemon about the agent's worktrees. whole true: all of the workspace is deleted, so the
// check is also for its base clones and for every other agent directory. false: the base clones do not matter. nil: the
// daemon looks at the base clones when it knows no other agent.
func (s *Service) checkCleanup(ctx context.Context, rowID int64, id uuid.UUID, whole *bool) cleanupAnswer {
	a, err := s.call(ctx, rowID, http.MethodGet, daemonhost.AgentPath(id, daemonhost.VerbCleanupCheck), wholeQuery(whole), nil)
	if err == daemonhost.ErrNoTunnel {
		return cleanupAnswer{detail: "the daemon is not connected"}
	}
	var unread *daemonhost.Unread
	if errors.As(err, &unread) {
		return cleanupAnswer{unread: true, detail: err.Error()}
	}
	if err != nil || a == nil {
		return cleanupAnswer{detail: "the daemon did not answer"}
	}
	if daemonhost.AgentGone(a) {
		return cleanupAnswer{unknownAgent: true}
	}
	if a.Status == http.StatusNotFound && messageOf(a.Body) == noSuchEndpoint {
		return cleanupAnswer{detail: "the daemon has no cleanup check (404 No such endpoint)"}
	}
	if a.Status != http.StatusOK {
		return cleanupAnswer{detail: "the daemon answered " + itoa(int64(a.Status))}
	}
	c, ok := cleanupCheckOf(a.Body)
	if !ok {
		return cleanupAnswer{unread: true, detail: "the daemon's answer is no cleanup check"}
	}
	return cleanupAnswer{found: true, check: c}
}

// maxListed bounds the entries read of a cleanup check's lists.
const maxListed = 200

func cleanupCheckOf(body []byte) (cleanupCheck, bool) {
	type entry struct {
		Repository string  `json:"repository"`
		Branch     *string `json:"branch"`
		Commits    *int    `json:"commits"`
		Worktree   string  `json:"worktree"`
	}
	var raw struct {
		Clean     *bool    `json:"clean"`
		Dirty     []any    `json:"dirty"`
		Unpushed  []*entry `json:"unpushed"`
		InRelease []*entry `json:"inRelease"`
		Delivered *bool    `json:"delivered"`
		Busy      *bool    `json:"busy"`
		Whole     bool     `json:"whole"`
	}
	if json.Unmarshal(body, &raw) != nil || raw.Clean == nil {
		return cleanupCheck{}, false
	}
	c := cleanupCheck{clean: *raw.Clean, busy: raw.Busy != nil && *raw.Busy, whole: raw.Whole}
	c.cut = len(raw.Dirty) > maxListed || len(raw.Unpushed) > maxListed
	c.delivered = c.clean
	if raw.Delivered != nil {
		c.delivered = *raw.Delivered
	}
	for i, d := range raw.Dirty {
		if i == maxListed {
			break
		}
		b, _ := json.Marshal(d)
		text := strings.Trim(string(b), `"`)
		c.dirty = append(c.dirty, cut(text, 500))
	}
	leftovers := func(in []*entry) []leftover {
		var out []leftover
		for i, e := range in {
			if i == maxListed {
				break
			}
			if e == nil {
				continue
			}
			l := leftover{repository: cut(e.Repository, 500), worktree: cut(e.Worktree, 500)}
			if e.Branch != nil {
				l.branch = ptr(cut(*e.Branch, 500))
			}
			if e.Commits != nil {
				l.commits = *e.Commits
			}
			out = append(out, l)
		}
		return out
	}
	c.unpushed, c.inRelease = leftovers(raw.Unpushed), leftovers(raw.InRelease)
	return c, true
}

// describe is Java AgentService.describe: the leftover work a check found.
func describe(c cleanupCheck) string {
	var parts []string
	if len(c.dirty) > 0 {
		parts = append(parts, "uncommitted changes in "+strings.Join(c.dirty, ", "))
	}
	for _, u := range c.unpushed {
		parts = append(parts, itoa(int64(u.commits))+" unpushed commit(s) in "+u.repository+onBranch(u.branch))
	}
	if len(parts) == 0 {
		return "nothing it could name"
	}
	return strings.Join(parts, "; ")
}

// describeInRelease names the commits a check found in a release.
func describeInRelease(c cleanupCheck) string {
	var parts []string
	for _, h := range c.inRelease {
		parts = append(parts, itoa(int64(h.commits))+" commit(s) in "+h.repository+onBranch(h.branch))
	}
	if len(parts) == 0 {
		return "nothing it could name"
	}
	return strings.Join(parts, "; ")
}

func onBranch(b *string) string {
	if b == nil {
		return " on a detached HEAD"
	}
	return " on " + *b
}
