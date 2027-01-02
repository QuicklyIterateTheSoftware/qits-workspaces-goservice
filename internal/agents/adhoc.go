package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/leader"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ad-hoc agents (qits-4755): a person leads them from a terminal, in a
// workspace container on their own machine. The agent is a named agent of its
// project, as a standing one is: work items are assigned to it, and its
// claims, Git refs, notices and waits follow them on the same paths
// (standing.go, standing_events.go, threads.go, deliveries.go).
//
// The scheduler never places, starts, restarts or nudges one. Its only steps
// here are: start the harness the person asked for once the daemon is there,
// say the turns that wait, write down that something stopped, and end a
// removal that the person asked for (adhoc_resolve.go).

// The codes of the ad-hoc API's refusals.
const (
	CodeAdhocAgent       = "ADHOC_AGENT"
	CodeAdhocNotLeader   = leader.CodeNotLeader
	CodeAdhocNameTaken   = "ADHOC_NAME_TAKEN"
	CodeAdhocOtherRepo   = "ADHOC_WORKSPACE_OF_OTHER_PROJECT"
	CodeAdhocOtherHome   = "ADHOC_WORKSPACE_OTHER_HOME"
	CodeAdhocNameUnclear = "ADHOC_NAME_AMBIGUOUS"
	// CodeAdhocOtherRun: the stop is for a run of the agent that is over, and another one runs.
	CodeAdhocOtherRun = "ADHOC_OTHER_RUN"
	// CodeAdhocLeaderGone: the agent's leader was deleted at qits-idp, so it gets no token.
	CodeAdhocLeaderGone = "ADHOC_LEADER_GONE"
)

// adhocBranchSpace is where an ad-hoc agent's branch lives: external/<name>.
const adhocBranchSpace = "external/"

func isAdhoc(a store.AgentWorktree) bool { return a.Kind == apigen.AgentKindAdhoc.String() }

// isNamed: a standing or an ad-hoc agent, whose work is what it is assigned.
func isNamed(a store.AgentWorktree) bool { return isStanding(a) || isAdhoc(a) }

// refuseAdhoc keeps the verbs of the agent API off a person's own agent. instead says what to do;
// NAME in it is the agent's name.
func refuseAdhoc(a store.AgentWorktree, instead string) error {
	if !isAdhoc(a) {
		return nil
	}
	return conflict(CodeAdhocAgent, "This is an ad-hoc agent. "+strings.ReplaceAll(instead, "NAME", deref(a.AgentName)))
}

// CodeAdhocAdminOnly refuses an admin agent to a person without qits:admin.
const CodeAdhocAdminOnly = "ADHOC_ADMIN_ONLY"

// MayUseAdmin refuses an admin agent to a caller without qits:admin: at the
// create, at each start and at a turn, for its leader may have lost the role.
// An admin agent may use one as its person may (qits-5614).
func MayUseAdmin(admin bool, c *auth.Claims) error {
	if !admin || (c != nil && c.HasRole(auth.RoleAdmin)) || isAdminAgents(c) {
		return nil
	}
	return &lifecycle.Refusal{Status: http.StatusForbidden, Code: CodeAdhocAdminOnly,
		Message: "Only a person with qits:admin, or an admin agent in its own workspace, may start or prompt an admin agent."}
}

// MayPrompt refuses a turn to an ad-hoc agent from anyone but its leader and
// the platform. Deliver answers for an agent that is not there.
func (s *Service) MayPrompt(ctx context.Context, id uuid.UUID, c *auth.Claims) error {
	if leader.Platform(c) {
		return nil
	}
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found || !isAdhoc(a) {
		return err
	}
	if a.WorkspaceID != nil {
		w, err := s.workspace(ctx, *a.WorkspaceID)
		if err != nil {
			return err
		}
		if w != nil && leader.Leads(c, *w) {
			return MayUseAdmin(a.AdminAgent, c)
		}
		by, isAgent, err := s.AdhocAdminAgent(ctx, c)
		if err != nil {
			return err
		}
		if isAgent && w != nil && by.workspace == w.ID && by.agent != a.ID {
			return MayUseAdmin(a.AdminAgent, c)
		}
	}
	return notLeader("this agent")
}

// AdhocCaller is who asks for something on ad-hoc agents: the person who leads
// them, or an admin agent for that person, in the workspace it runs in itself
// (qits-5614).
type AdhocCaller struct {
	// Leader is the person's qits-idp subject.
	Leader string
	// agent is the admin agent that asks and workspace the row it is in; both
	// zero for the person.
	agent     uuid.UUID
	workspace int64
}

// AdhocPerson is the person with this subject.
func AdhocPerson(subject string) AdhocCaller { return AdhocCaller{Leader: subject} }

func (c AdhocCaller) isAgent() bool { return c.agent != uuid.Nil }

const adhocAgentByPrefix = "agent:"

// startedBy is the record of who started an agent. Nothing is decided by it.
func (c AdhocCaller) startedBy() string {
	if c.isAgent() {
		return adhocAgentByPrefix + c.agent.String()
	}
	return c.Leader
}

// kindAdminAgent is the context kind of an admin agent's own token.
const kindAdminAgent = "workspace-admin"

// isAdminAgents: the token is of an admin agent's kind and no delegate's. That
// the agent is still there says only AdhocAdminAgent.
func isAdminAgents(c *auth.Claims) bool {
	return c != nil && c.ContextKind == kindAdminAgent && c.HasRole(roleAdminAgent) && len(c.Act) == 0
}

const roleAdminAgent = "qits:admin-agent"

// AdhocAdminAgent is the caller as an admin agent, false when they are none.
// The agent is found by the subject of its token, never by a claim.
func (s *Service) AdhocAdminAgent(ctx context.Context, c *auth.Claims) (none AdhocCaller, _ bool, _ error) {
	if !isAdminAgents(c) || strings.TrimSpace(c.Subject) == "" {
		return none, false, nil
	}
	a, err := s.q.FindActiveAgentByTokenSubject(ctx, c.Subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, false, nil
	}
	if err != nil || !isAdhoc(a) || !a.AdminAgent || a.WorkspaceID == nil {
		return none, false, err
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil || w == nil || !w.Adhoc || strings.TrimSpace(deref(w.Leader)) == "" {
		return none, false, err
	}
	return AdhocCaller{Leader: *w.Leader, agent: a.ID, workspace: w.ID}, true, nil
}

// CodeAdhocOtherWorkspace refuses an admin agent what is outside its own workspace.
const CodeAdhocOtherWorkspace = "ADHOC_OTHER_WORKSPACE"

// CodeAdhocItself refuses an admin agent to start, stop or remove itself.
const CodeAdhocItself = "ADHOC_ITSELF"

// CodeAdhocWorkspaceFull refuses an admin agent one more agent in its workspace.
const CodeAdhocWorkspaceFull = "ADHOC_WORKSPACE_FULL"

// CodeAdhocWorkspaceStopped refuses an admin agent a start that would need a new lease.
const CodeAdhocWorkspaceStopped = "ADHOC_WORKSPACE_STOPPED"

// adhocAgentsMax is how many live agents a workspace may have for an admin
// agent to add one: the person's CLI has keys for that many. A person may add more.
const adhocAgentsMax = 10

// mayReach refuses an admin agent every workspace but its own. It is asked
// under adhocLock before each change, so an agent removed meanwhile changes
// nothing, and the workspace is never left without an agent by one.
func (s *Service) mayReach(ctx context.Context, by AdhocCaller, w store.Workspace) error {
	if !by.isAgent() {
		return nil
	}
	self, found, err := s.getAgent(ctx, by.agent)
	if err != nil {
		return err
	}
	if !found || self.State != apigen.AgentStateActive.String() || by.workspace != w.ID {
		return &lifecycle.Refusal{Status: http.StatusForbidden, Code: CodeAdhocOtherWorkspace,
			Message: "An admin agent may use only the ad-hoc agents of the workspace it runs in."}
	}
	return nil
}

// notItself refuses an admin agent a verb on its own agent.
func notItself(by AdhocCaller, a store.AgentWorktree, verb string) error {
	if by.agent != a.ID {
		return nil
	}
	return conflict(CodeAdhocItself, "An agent may not "+verb+" itself; its person does that.")
}

// needsNoLease refuses an admin agent a start in a workspace that is not up:
// the lease that it needs is for the person's CLI to claim.
func needsNoLease(by AdhocCaller, w store.Workspace) error {
	if !by.isAgent() || liveRuntime(w) {
		return nil
	}
	return conflict(CodeAdhocWorkspaceStopped, "Workspace "+w.WorkspaceID+" is stopped; its person starts it.")
}

// roomForAnother refuses an admin agent the agent after the tenth.
func (s *Service) roomForAnother(ctx context.Context, by AdhocCaller, w store.Workspace) error {
	if !by.isAgent() {
		return nil
	}
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
	if err != nil || len(live) < adhocAgentsMax {
		return err
	}
	return conflict(CodeAdhocWorkspaceFull, fmt.Sprintf("Workspace %s has %d agents, stopped ones included, and an agent may add none beyond %d. Remove one first.",
		w.WorkspaceID, len(live), adhocAgentsMax))
}

// AdhocRequest creates an ad-hoc agent.
type AdhocRequest struct {
	// Caller asks for the agent; By is their name for the log.
	Caller    AdhocCaller
	By        string
	ProjectID string
	// Name is the agent's; "" makes one up.
	Name string
	// Workspace is the leader's ad-hoc workspace to put it in, by its id or
	// its label (ws-18); "" opens a new one, and is its own for an admin agent.
	Workspace string
	WorkID    string
	Harness   string
	// Admin makes an admin agent. The API has checked with MayUseAdmin that
	// the caller may.
	Admin bool
	// Home is where the workspace runs: "" or "lease" for a local lease on the
	// leader's machine, "nodes" for a non-admin container on nodes-control (qits-6151).
	Home string
}

// AdhocAgent is an ad-hoc agent as its leader sees it.
type AdhocAgent = apigen.AdhocAgentDto

// AdhocWorkItem is an open work item assigned to the agent.
type AdhocWorkItem = apigen.AdhocWorkItem

// AdhocWorkspace is the workspace an ad-hoc agent is in. RuntimeStatus QUEUED
// means its lease waits for the leader to claim it.
//
// A container is never replaced by itself, so its daemon stays the one of the
// image its lease was given (qits-4990): DaemonVersion is the connected
// daemon's release, ImageVersion the image tag a new lease gets now, and
// DaemonOutdated says that they differ, which a replace (ReplaceAdhoc) mends.
type AdhocWorkspace = apigen.AdhocWorkspace

// adhocDaemon is the version of the daemon connected for row rowID, nil when
// none is or it said none, and whether it is not the image's. A service that
// knows no image version calls no daemon outdated.
func (s *Service) adhocDaemon(rowID int64) (version *string, outdated bool) {
	if !s.daemonLive(rowID) {
		return nil, false
	}
	v := s.daemonSeen(rowID).version
	if v == "" {
		return nil, false
	}
	image := strings.TrimSpace(s.ImageVersion)
	return &v, image != "" && v != image
}

// AdhocRemoval is a removal's answer.
type AdhocRemoval = apigen.AdhocRemoval

// adhocNamePattern: lower-case words joined by "-". No word is only digits,
// so external/<name> never reads as a work item's branch (workBranch).
var adhocNamePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(-[0-9]*[a-z][a-z0-9]*)*$`)

const adhocNameMax = 50

// adhocFirstTurn is the first turn of a new ad-hoc agent: it reads the guide of guideVariant, which
// sends it to no work by itself. item is the one it was made for: that is a request to work on it.
func adhocFirstTurn(item string) string {
	const guide = "Run `qits help guide` to pick up the platform's current guide for you. "
	if item != "" {
		return notify.WrapNotification(guide + "Then start on " + item + ", which you were started for.")
	}
	return notify.WrapNotification(guide + "Then say in one line that you are ready. Start on work only when you are asked to.")
}

// guideVariantEnv tells the CLI which guide `qits help guide` prints: no token says that its agent is ad-hoc.
const (
	guideVariantEnv = "QITS_GUIDE_VARIANT"
	guideVariant    = "adhoc"
)

var (
	adhocColours = []string{"amber", "azure", "coral", "cyan", "ebony", "green", "indigo", "ivory", "jade", "lilac",
		"olive", "pearl", "plum", "rose", "ruby", "rusty", "silver", "teal", "umber", "violet"}
	adhocAnimals = []string{"badger", "bison", "crane", "falcon", "ferret", "fox", "gecko", "heron", "ibis", "lynx",
		"marten", "newt", "otter", "owl", "panda", "raven", "seal", "stoat", "tapir", "wren"}
)

func madeUpAdhocName() string {
	return "adhoc-" + adhocColours[rand.IntN(len(adhocColours))] + "-" + adhocAnimals[rand.IntN(len(adhocAnimals))]
}

// displayName is what people see an agent called: `Ad hoc <n>` for an ad-hoc agent without a name from a person
// (qits-5788), else its name. The name stays the identifier. A removed agent goes by its name again, since another
// one may have its number.
func displayName(a store.AgentWorktree) string {
	if a.AdhocNumber != nil && a.State != apigen.AgentStateRemoved.String() {
		return numberedName(*a.AdhocNumber)
	}
	return deref(a.AgentName)
}

func numberedName(number int32) string { return fmt.Sprintf("Ad hoc %d", number) }

// shownSessionName is the session name kept on the agent's row, as it is answered: a removed agent's has its name
// where its number was, as displayName. The row keeps what the session was called.
func shownSessionName(a store.AgentWorktree) string {
	name := deref(a.SessionName)
	if a.AdhocNumber == nil || a.State != apigen.AgentStateRemoved.String() {
		return name
	}
	counter := counterOf.FindString(name)
	if name[len(counter):] != numberedName(*a.AdhocNumber) {
		return name // it names an item
	}
	return counter + displayName(a)
}

// adhocClash says why name cannot be used beside the agent named other, ""
// when it can. A name that continues another ("fox", "fox-red") is refused:
// each agent may push external/<name>-*, so one could push the other's branch.
func adhocClash(name, other string) string {
	name, other = strings.ToLower(name), strings.ToLower(other)
	switch {
	case name == other:
		return "An agent of this project is already named " + other + "."
	case strings.HasPrefix(name, other+"-") || strings.HasPrefix(other, name+"-"):
		return "The name " + name + " is too close to the agent " + other + ": one could push the other's branches."
	}
	return ""
}

// adhocName checks the name asked for, or makes one up that is free.
func (s *Service) adhocName(ctx context.Context, proj projectRef, declared []StandingAgentDecl, asked string) (string, error) {
	named, err := s.namedAgents(ctx, proj)
	if err != nil {
		return "", err
	}
	clash := func(name string) string {
		if name == "desk" {
			return "The name desk is the project's delivery desk."
		}
		for _, d := range declared {
			if strings.EqualFold(trimSpace(d.Name), name) {
				return "The project declares a standing agent named " + name + "."
			}
		}
		for _, a := range named {
			if isStanding(a) && !strings.EqualFold(deref(a.AgentName), name) {
				continue
			}
			if why := adhocClash(name, deref(a.AgentName)); why != "" {
				return why
			}
		}
		return ""
	}
	if asked = trimSpace(asked); asked != "" {
		if len(asked) > adhocNameMax || !adhocNamePattern.MatchString(asked) {
			return "", badRequest(fmt.Sprintf("Invalid name: use lower-case letters, digits and '-', at most %d characters, "+
				"with a letter in every part.", adhocNameMax))
		}
		if why := clash(asked); why != "" {
			return "", conflict(CodeAdhocNameTaken, why)
		}
		return asked, nil
	}
	for range 200 {
		if name := madeUpAdhocName(); clash(name) == "" {
			return name, nil
		}
	}
	return "", conflict(CodeAdhocNameTaken, "No free name was found; give the agent one.")
}

// CreateAdhoc creates an ad-hoc agent in the leader's named workspace or in a
// new one, and makes sure that workspace has a lease for the leader to claim.
func (s *Service) CreateAdhoc(ctx context.Context, r AdhocRequest) (AdhocAgent, error) {
	if r.Harness == "" {
		r.Harness = apigen.AgentHarnessClaude.String()
	}
	proj, declared, err := s.adhocProject(ctx, r.ProjectID)
	if err != nil {
		return AdhocAgent{}, err
	}
	var item WorkItem
	if ref := trimSpace(r.WorkID); ref != "" {
		var found bool
		if item, found, err = s.Projects.WorkItem(ctx, ref); err != nil {
			return AdhocAgent{}, projectsAway(err)
		}
		if !found {
			return AdhocAgent{}, notFound("Work item not found: " + cut(ref, 64))
		}
	}
	repository, err := s.resolveWrapperRepo(ctx, proj.slug)
	if err != nil {
		return AdhocAgent{}, projectsAway(err)
	}
	if repository.RepositoryID == "" {
		return AdhocAgent{}, notFound("The project " + proj.slug + " has no wrapper repository " + proj.slug + "-" + proj.slug + ".")
	}

	s.adhocLock.Lock()
	defer s.adhocLock.Unlock()
	name, err := s.adhocName(ctx, proj, declared, r.Name)
	if err != nil {
		return AdhocAgent{}, err
	}
	nodes := r.Home == apigen.WorkspaceHomeNodes.String()
	if nodes && r.Admin {
		return AdhocAgent{}, &lifecycle.Refusal{Status: http.StatusForbidden, Code: CodeAdhocAdminOnly,
			Message: "Node-hosted ad-hoc agents cannot be admin agents."}
	}
	var w store.Workspace
	if r.Caller.isAgent() && trimSpace(r.Workspace) == "" {
		r.Workspace = itoa(r.Caller.workspace)
	}
	fresh := trimSpace(r.Workspace) == ""
	claimedStandby := false
	if fresh {
		if nodes {
			if !r.Admin {
				w, claimedStandby, err = s.Lifecycle.ClaimStandbyForAdhoc(ctx, repository.Key(), r.Caller.Leader)
			}
			if err == nil && !claimedStandby {
				w, err = s.Lifecycle.CreateAdhocSlotOnNodes(ctx, repository.Key(), r.Caller.Leader)
			}
		} else {
			w, err = s.Lifecycle.CreateAdhocSlot(ctx, repository.Key(), r.Caller.Leader, r.Admin)
		}
	} else {
		w, err = s.adhocWorkspace(ctx, r.Workspace, r.Caller)
	}
	if err != nil {
		return AdhocAgent{}, err
	}
	if !fresh && nodes != isNodeHome(w) {
		if nodes {
			return AdhocAgent{}, conflict(CodeAdhocOtherHome, "Workspace "+w.WorkspaceID+" is a local-leased ad-hoc workspace, not node-hosted.")
		}
		return AdhocAgent{}, conflict(CodeAdhocOtherHome, "Workspace "+w.WorkspaceID+" is a node-hosted ad-hoc workspace; pass home=nodes.")
	}
	if isNodeHome(w) && r.Admin {
		return AdhocAgent{}, &lifecycle.Refusal{Status: http.StatusForbidden, Code: CodeAdhocAdminOnly,
			Message: "Node-hosted ad-hoc agents cannot be admin agents."}
	}
	undo := func() {
		if fresh {
			s.warn("undo an ad-hoc workspace", s.Lifecycle.DiscardAdhoc(context.WithoutCancel(ctx), w.ID, "Its agent could not be created.", false))
		}
	}
	if !w.Repository().Is(repository) {
		return AdhocAgent{}, conflict(CodeAdhocOtherRepo, "Workspace "+w.WorkspaceID+" is of another project than "+proj.slug+".")
	}
	if err := needsNoLease(r.Caller, w); err != nil {
		return AdhocAgent{}, err
	}
	if err := s.roomForAnother(ctx, r.Caller, w); err != nil {
		return AdhocAgent{}, err
	}
	if !claimedStandby {
		if w, err = s.Lifecycle.StartAdhoc(ctx, w.ID); err != nil {
			undo()
			return AdhocAgent{}, err
		}
	}
	now := s.now()
	repoProject, repoName := repository.Names()
	in := store.InsertAdhocAgentParams{ID: uuid.Must(uuid.NewV7()), WorkspaceID: &w.ID, RepositoryID: repository.RepositoryID,
		RepositoryProject: repoProject, RepositoryName: repoName,
		ProjectSlug: &proj.slug, AgentName: &name, WrapperBranch: ptr(adhocBranchSpace + name),
		Harness: r.Harness, CreatedAt: now, PlacedAt: &now, CausationID: causation(ctx), AdminAgent: r.Admin,
		Numbered: trimSpace(r.Name) == "", StartedBy: ptr(r.Caller.startedBy())}
	if work := item.ref(); !work.IsZero() {
		in.EntityID = &item.QualifiedID
		id := cmp.Or(item.ID, work.QualifiedID)
		switch strings.ToUpper(item.Archetype) {
		case "TICKET":
			in.TicketID = &id
		case "EPIC":
			in.EpicID = &id
		}
	}
	a, err := s.q.InsertAdhocAgent(ctx, in)
	for range 3 { // another process of this service took the number
		if !violates(err, "uq_agent_worktree_active_adhoc_number") {
			break
		}
		a, err = s.q.InsertAdhocAgent(ctx, in)
	}
	if err != nil {
		undo()
		if uniqueViolation(err) {
			return AdhocAgent{}, conflict(CodeAdhocNameTaken, "An agent of this project is already named "+name+".")
		}
		return AdhocAgent{}, err
	}
	verb := "created"
	if a.AdminAgent {
		verb = "created as an admin agent"
	}
	s.audit(a, verb, r.By, "", a.RunState)
	// Items may be assigned to the name already. What fails here, the standing reconcile does.
	if _, err := s.settleStandingClaims(ctx, a, proj.slug, name); err != nil {
		s.log().Warn("could not read the work assigned to a new ad-hoc agent; the reconcile will", "agent", a.ID, "error", err)
	}
	if s.mintToken(ctx, a.ID) { // a sign-in outlives its deleted person by some minutes
		s.markRemoved(ctx, a.ID, RemovedDiscarded, false, detailLeaderGone, provisionFailedBy)
		undo()
		return AdhocAgent{}, leaderGone()
	}
	s.settled(ctx, a)
	s.Kick()
	return s.adhocByID(ctx, a.ID)
}

func projectsAway(err error) error {
	return &lifecycle.Refusal{Status: http.StatusServiceUnavailable, Message: "The project could not be looked up; try again shortly: " + cut(err.Error(), 300)}
}

// adhocProject is the project named by its id or its slug, and the standing agents it declares.
func (s *Service) adhocProject(ctx context.Context, ref string) (none projectRef, _ []StandingAgentDecl, _ error) {
	ref = trimSpace(ref)
	if ref == "" {
		return none, nil, badRequest("projectId must not be blank")
	}
	if s.Projects == nil {
		return none, nil, projectsAway(errors.New("qits-projects is not configured"))
	}
	all, err := s.Projects.ListProjects(ctx)
	if err != nil {
		return none, nil, projectsAway(err)
	}
	p, err := s.projectNamed(ctx, projectRefOf(ref, ""))
	if err != nil {
		return none, nil, projectsAway(err)
	}
	i := slices.IndexFunc(all, func(d ProjectDecl) bool { return d.Slug == p.slug })
	if i < 0 {
		return none, nil, notFound("Project not found: " + cut(ref, 100))
	}
	return p, all[i].StandingAgents, nil
}

// adhocWorkspace is an ad-hoc workspace the caller may use, by its id or its label.
func (s *Service) adhocWorkspace(ctx context.Context, ref string, by AdhocCaller) (store.Workspace, error) {
	unknown := notFound("Ad-hoc workspace not found: " + cut(ref, 64))
	var id int64
	digits := strings.TrimPrefix(trimSpace(ref), "ws-")
	if _, err := fmt.Sscanf(digits, "%d", &id); err != nil || itoa(id) != digits {
		return store.Workspace{}, unknown
	}
	w, err := s.activeWorkspace(ctx, id)
	if err != nil {
		return store.Workspace{}, err
	}
	if w == nil || !w.Adhoc {
		return store.Workspace{}, unknown
	}
	if by.Leader == "" || deref(w.Leader) != by.Leader {
		return *w, notLeader("workspace " + w.WorkspaceID)
	}
	return *w, s.mayReach(ctx, by, *w)
}

func notLeader(what string) error { return leader.Refused(what) }

// AdhocAgents are the live agents that the caller may use, newest first: a
// person's own, or for an admin agent those of its workspace, itself included.
func (s *Service) AdhocAgents(ctx context.Context, by AdhocCaller) ([]AdhocAgent, error) {
	rows, err := s.q.ListLiveAdhocAgentsByLeader(ctx, by.Leader)
	if err != nil {
		return nil, err
	}
	if by.isAgent() {
		rows = slices.DeleteFunc(rows, func(a store.AgentWorktree) bool { return !by.shares(a) })
	}
	return s.adhocViews(ctx, rows)
}

// shares: the agent is in the workspace of the admin agent that asks.
func (c AdhocCaller) shares(a store.AgentWorktree) bool {
	return a.WorkspaceID != nil && *a.WorkspaceID == c.workspace
}

// AdhocAgent is one of the agents that the caller may use, by its id or its name.
func (s *Service) AdhocAgent(ctx context.Context, by AdhocCaller, ref string) (AdhocAgent, error) {
	a, _, err := s.ownAdhoc(ctx, by, ref)
	if err != nil {
		return AdhocAgent{}, err
	}
	return s.adhocByID(ctx, a.ID)
}

// ownAdhoc is the live agent named by ref that the caller may use, and its workspace.
func (s *Service) ownAdhoc(ctx context.Context, by AdhocCaller, ref string) (store.AgentWorktree, store.Workspace, error) {
	none := func(err error) (store.AgentWorktree, store.Workspace, error) {
		return store.AgentWorktree{}, store.Workspace{}, err
	}
	unknown := notFound("Ad-hoc agent not found: " + cut(ref, 64))
	if by.Leader == "" {
		return none(notLeader("this agent"))
	}
	id, err := uuid.Parse(ref)
	if err != nil {
		own, err := s.q.ListLiveAdhocAgentsByLeader(ctx, by.Leader)
		if err != nil {
			return none(err)
		}
		own = slices.DeleteFunc(own, func(a store.AgentWorktree) bool { return !strings.EqualFold(deref(a.AgentName), ref) })
		if by.isAgent() && slices.ContainsFunc(own, by.shares) { // another project's agent of that name is none of its business
			own = slices.DeleteFunc(own, func(a store.AgentWorktree) bool { return !by.shares(a) })
		}
		switch len(own) {
		case 0:
			return none(unknown)
		case 1:
			id = own[0].ID
		default:
			return none(conflict(CodeAdhocNameUnclear, "You lead "+itoa(int64(len(own)))+" agents named "+cut(ref, 64)+
				", each in another project; name one by its id."))
		}
	}
	a, found, err := s.getAgent(ctx, id)
	if err != nil {
		return none(err)
	}
	if !found || !isAdhoc(a) || a.State == apigen.AgentStateRemoved.String() || a.WorkspaceID == nil {
		return none(unknown)
	}
	w, err := s.workspace(ctx, *a.WorkspaceID)
	if err != nil {
		return none(err)
	}
	if w == nil {
		return none(unknown)
	}
	if deref(w.Leader) != by.Leader {
		return none(notLeader("this agent"))
	}
	if err := s.mayReach(ctx, by, *w); err != nil {
		return none(err)
	}
	return a, *w, nil
}

// isNodeHome tells whether the workspace's container is placed on a cluster node via nodes-control.
func isNodeHome(w store.Workspace) bool {
	return w.Home != nil && *w.Home == apigen.WorkspaceHomeNodes.String()
}

// IsNodeNonAdminAdhoc tells whether ref names a live non-admin ad-hoc agent led by by in a
// node-placed workspace (qits-6151).
func (s *Service) IsNodeNonAdminAdhoc(ctx context.Context, by AdhocCaller, ref string) (bool, error) {
	a, w, err := s.ownAdhoc(ctx, by, ref)
	if err != nil {
		return false, err
	}
	return !a.AdminAgent && isNodeHome(w), nil
}

// liveRuntime: the workspace has a lease, or a container/placement in flight on nodes-control, that is to be claimed or runs.
func liveRuntime(w store.Workspace) bool {
	switch w.RuntimeStatus {
	case apigen.WorkspaceRuntimeStatusQueued.String(), apigen.WorkspaceRuntimeStatusProvisioning.String(), apigen.WorkspaceRuntimeStatusRunning.String():
		return w.LeaseID != nil || w.ContainerID != nil || (isNodeHome(w) && (w.CommissionedTokenID != nil || w.QueuedAt != nil))
	case apigen.WorkspaceRuntimeStatusStopped.String():
		// A node-placed workspace whose start is in flight (before RecordContainer writes PROVISIONING)
		// or waiting for room on nodes-control keeps its token or queued_at until the start settles.
		return isNodeHome(w) && (w.CommissionedTokenID != nil || w.QueuedAt != nil)
	}
	return false
}

// StartAdhoc brings an agent back: its workspace has a lease to claim or runs,
// and its harness is started on its session once the daemon is there. An agent
// that runs is left alone.
func (s *Service) StartAdhoc(ctx context.Context, caller AdhocCaller, ref, by string) (AdhocAgent, error) {
	s.adhocLock.Lock()
	defer s.adhocLock.Unlock()
	a, w, err := s.ownAdhoc(ctx, caller, ref)
	if err != nil {
		return AdhocAgent{}, err
	}
	if err := notItself(caller, a, "start"); err != nil {
		return AdhocAgent{}, err
	}
	if claimedForRemoval(a) {
		return AdhocAgent{}, conflict(CodeRemoved, beingRemovedText)
	}
	if claimed, err := claimedForTransitionTx(ctx, s.q, a.ID); err != nil {
		return AdhocAgent{}, err
	} else if claimed {
		return AdhocAgent{}, conflict(CodeRemoved, beingTransitionedText)
	}
	if a.RunState == apigen.AgentRunStateRunning.String() && liveRuntime(w) {
		return s.adhocByID(ctx, a.ID)
	}
	if err := needsNoLease(caller, w); err != nil {
		return AdhocAgent{}, err
	}
	if s.mintToken(ctx, a.ID) { // before anything starts
		return AdhocAgent{}, leaderGone()
	}
	if _, err := s.Lifecycle.StartAdhoc(ctx, w.ID); err != nil {
		return AdhocAgent{}, err
	}
	s.forget(a.ID)
	before := a.RunState
	if err := s.tx(ctx, func(q *store.Queries) error {
		row, err := lockedLive(ctx, q, a.ID)
		if err != nil {
			return err
		}
		if claimedForRemoval(row) {
			return conflict(CodeRemoved, beingRemovedText)
		}
		if claimed, err := claimedForTransitionTx(ctx, q, row.ID); err != nil {
			return err
		} else if claimed {
			return conflict(CodeRemoved, beingTransitionedText)
		}
		s.stopRemoving(&row, true) // who starts it wants it; why it stayed is of its last run
		row.RunState = apigen.AgentRunStateRunning.String()
		row.PlacedAt, row.StartedAt = ptr(s.now()), nil
		row.WaitingSince, row.StartRefusal, row.StartRefusedAt = nil, nil, nil
		a = row
		if row.RemovalAskedAt != nil {
			if err := q.SetAdhocRemoval(ctx, store.SetAdhocRemovalParams{ID: row.ID}); err != nil {
				return err
			}
		}
		return update(ctx, q, row)
	}); err != nil {
		return AdhocAgent{}, err
	}
	s.audit(a, "started", by, before, a.RunState)
	s.settled(ctx, a)
	s.Kick()
	return s.adhocByID(ctx, a.ID)
}

// StopAdhoc stops an agent's harness; its worktree and session stay. The
// workspace stops with its last running agent. command names the run that the
// stop is for, "" any: a stop that comes late does not end the next run (qits-5470).
func (s *Service) StopAdhoc(ctx context.Context, caller AdhocCaller, ref, command, by string) (AdhocAgent, error) {
	s.adhocLock.Lock()
	defer s.adhocLock.Unlock()
	a, w, err := s.ownAdhoc(ctx, caller, ref)
	if err != nil {
		return AdhocAgent{}, err
	}
	if err := notItself(caller, a, "stop"); err != nil {
		return AdhocAgent{}, err
	}
	stopped, err := s.stopWhen(ctx, a.ID, by, func(row store.AgentWorktree) bool {
		return command == "" || row.RunState != apigen.AgentRunStateRunning.String() || row.StartedAt != nil && deref(row.CommandID) == command
	})
	if err != nil {
		return AdhocAgent{}, err
	}
	if !stopped {
		return AdhocAgent{}, conflict(CodeAdhocOtherRun, "The agent "+deref(a.AgentName)+" was started again, and that run goes on: the one this stop is for is over.")
	}
	if err := s.endAdhocWhenQuiet(ctx, w.ID, by); err != nil {
		return AdhocAgent{}, err
	}
	return s.adhocByID(ctx, a.ID)
}

// RemoveAdhoc removes an agent, without force only when nothing in its
// worktree would be lost. Its workspace goes with its last agent.
func (s *Service) RemoveAdhoc(ctx context.Context, caller AdhocCaller, ref string, force bool, by string) (AdhocRemoval, error) {
	s.adhocLock.Lock()
	defer s.adhocLock.Unlock()
	a, w, err := s.ownAdhoc(ctx, caller, ref)
	if err != nil {
		return AdhocRemoval{}, err
	}
	if err := notItself(caller, a, "remove"); err != nil {
		return AdhocRemoval{}, err
	}
	out, _, err := s.removeAdhoc(ctx, caller, a, w, force, by)
	return out, err
}

// removeAdhoc is RemoveAdhoc of an agent that was read, and what its daemon found. The caller holds adhocLock.
func (s *Service) removeAdhoc(ctx context.Context, caller AdhocCaller, a store.AgentWorktree, w store.Workspace, force bool, by string) (none AdhocRemoval, _ cleanupAnswer, _ error) {
	// Nothing was ever started there, so there is no worktree to ask about.
	force = force || !mayHoldWorktree(a, w.ID)
	answer, err := s.mayDiscard(ctx, a, force)
	if err != nil {
		return none, answer, err
	}
	detail := "discarded by a person"
	if caller.isAgent() {
		detail = "discarded by an admin agent"
	}
	s.discardNow(ctx, a, answer, detail, by)
	out, err := s.afterAdhoc(ctx, a, w, by)
	return out, answer, err
}

// afterAdhoc ends what a removed agent leaves: its workspace goes with its last agent.
func (s *Service) afterAdhoc(ctx context.Context, a store.AgentWorktree, w store.Workspace, by string) (AdhocRemoval, error) {
	out := AdhocRemoval{AgentID: a.ID.String(), WorkspaceID: w.WorkspaceID, WorkspaceRemoved: false}
	left, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
	if err != nil {
		return AdhocRemoval{}, err
	}
	if len(left) > 0 {
		return out, s.endAdhocWhenQuiet(ctx, w.ID, by)
	}
	out.WorkspaceRemoved = true
	return out, s.removeAdhocWorkspace(ctx, w, true)
}

// removeAdhocWorkspace removes a workspace without agents. byLeader: its leader removed the last one.
func (s *Service) removeAdhocWorkspace(ctx context.Context, w store.Workspace, byLeader bool) error {
	if err := s.Lifecycle.DiscardAdhoc(ctx, w.ID, removedNoAgentLeft, byLeader); err != nil {
		return err
	}
	s.log().Info("an ad-hoc workspace was removed: no agent left in it", "workspace", w.ID)
	s.Lifecycle.AnnounceRemoved(ctx, w.ID, w.Repository().Key(), lifecycle.RemovedNoAgentLeft)
	return nil
}

// endAdhocWhenQuiet ends the lease of an ad-hoc workspace no agent runs in. It waits for a removal whose end is not
// known: only the daemon in there can tell it.
func (s *Service) endAdhocWhenQuiet(ctx context.Context, rowID int64, by string) error {
	w, err := s.activeWorkspace(ctx, rowID)
	if err != nil || w == nil || !liveRuntime(*w) {
		return err
	}
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil || len(live) == 0 || !allStopped(live) || slices.ContainsFunc(live, claimedForRemoval) {
		return err
	}
	for _, a := range live {
		if going, err := transitionGoesOnTx(ctx, s.q, a.ID); err != nil || going {
			return err
		}
	}
	s.log().Info("an ad-hoc workspace stops: no agent runs in it", "workspace", rowID)
	return s.Lifecycle.StopAdhoc(ctx, rowID, by)
}

// sweepAdhoc is the scheduler's part for ad-hoc workspaces: one with no
// running agent gives its lease back, one a failed create left empty goes. It
// never starts one. While the API works on one, the next pass looks again.
func (s *Service) sweepAdhoc(ctx context.Context) {
	if !s.adhocLock.TryLock() {
		return
	}
	defer s.adhocLock.Unlock()
	s.resolveRemovals(ctx)
	s.resolveTransitions(ctx)
	s.sweepAdhocQuota(ctx)
	slots, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		s.warn("ad-hoc", err)
		return
	}
	for _, w := range slots {
		if !w.Adhoc || w.Standby {
			continue
		}
		live, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
		switch {
		case err != nil:
		case len(live) > 0:
			err = s.endAdhocWhenQuiet(ctx, w.ID, provisionFailedBy)
		case w.CreatedAt.Before(s.now().Add(-orphanSlotGrace)):
			err = s.removeAdhocWorkspace(ctx, w, false)
		}
		s.warn("ad-hoc", err)
	}
}

// driveAdhoc is drive's look at an ad-hoc agent before its harness: false
// when there is nothing to start or say now. It starts no workspace.
func (s *Service) driveAdhoc(ctx context.Context, a store.AgentWorktree, w *store.Workspace) bool {
	if s.heldForReplace(w) {
		return false
	}
	if w == nil || w.Status != apigen.WorkspaceStatusActive.String() || !liveRuntime(*w) {
		s.adhocStopped(ctx, a, "its workspace is stopped")
		return false
	}
	if !s.daemonLive(w.ID) {
		return false
	}
	if s.isStarted(a.ID) || a.StartedAt == nil {
		return true
	}
	// The daemon's connection is new. The harness is the person's: it is
	// followed if it still runs, and never launched again without them.
	h, o := s.harnessOn(ctx, w.ID, a.ID)
	switch {
	case o == outcomeUnknownAgent || (o == outcomeOK && !h.Running):
		s.adhocStopped(ctx, a, "its harness is gone")
	case o == outcomeOK:
		s.warn("follow", s.tx(ctx, func(q *store.Queries) error {
			row, found, err := lockAgent(ctx, q, a.ID)
			if err != nil || !found || halted(row) {
				return err
			}
			if c := nonBlank(h.CommandID); c != nil {
				row.CommandID = c
			}
			if id := nonBlank(h.SessionID); id != nil {
				row.SessionID = id
			}
			s.mu.Lock()
			s.started[a.ID] = w.ID
			s.mu.Unlock()
			return update(ctx, q, row)
		}))
		s.changed(a.Repository().Key(), &w.ID, TopicAgents)
	}
	return false
}

// harness is what a daemon says of an agent's worktree (GET agent-worktrees/<id>).
type harness struct {
	Running   bool    `json:"harnessRunning"`
	CommandID *string `json:"commandId"`
	SessionID *string `json:"sessionId"`
}

func (s *Service) harnessOn(ctx context.Context, rowID int64, id uuid.UUID) (harness, outcome) {
	var h harness
	a, err := s.call(ctx, rowID, http.MethodGet, daemonhost.AgentPath(id, ""), nil, nil)
	if err != nil {
		return h, outcomeUnreachable
	}
	o := daemonhost.OutcomeOf(a, nil)
	if o == outcomeOK && json.Unmarshal(a.Body, &h) != nil {
		return harness{}, outcomeUnreachable
	}
	return h, o
}

// adhocStopped writes an ad-hoc agent STOPPED: its harness ended, or its
// workspace did. The next pass gives the lease back when it was the last.
func (s *Service) adhocStopped(ctx context.Context, a store.AgentWorktree, why string) {
	stopped := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || halted(row) {
			return err
		}
		// A start since a was read: its workspace is live again and the harness is still to come.
		if a.StartedAt != nil && row.StartedAt == nil {
			return nil
		}
		if a.StartedAt == nil && row.WorkspaceID != nil {
			w, err := q.GetWorkspace(ctx, *row.WorkspaceID)
			if err != nil || liveRuntime(w) {
				return err
			}
		}
		row.RunState, row.WaitingSince = apigen.AgentRunStateStopped.String(), nil
		unplaced(&row)
		stopped, a = true, row
		return update(ctx, q, row)
	})
	if err != nil || !stopped {
		s.warn("ad-hoc stop", err)
		return
	}
	s.forget(a.ID)
	s.audit(a, "stopped: "+why, "their machine", apigen.AgentRunStateRunning.String(), a.RunState)
	s.Feed.AgentsChanged(a.ID.String())
	s.settled(ctx, a)
	s.Kick()
}

// adhocExited: a harness of an ad-hoc agent ended, however it ended. One the
// row does not name yet is remembered for the start whose answer is on its way.
func (s *Service) adhocExited(ctx context.Context, a store.AgentWorktree, m daemonproto.AgentHarnessExit) {
	command := deref(nonBlank(m.CommandID))
	if a.StartedAt == nil || deref(a.CommandID) != command {
		s.mu.Lock()
		s.adhocExits[a.ID] = command
		s.mu.Unlock()
		return
	}
	s.adhocStopped(ctx, a, "its harness ended")
}

// exitedAlready: the harness a start just answered for has ended since.
func (s *Service) exitedAlready(id uuid.UUID, command *string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, ok := s.adhocExits[id]
	delete(s.adhocExits, id)
	return ok && last != "" && last == deref(command)
}

// reconcileAdhocClaims settles the ad-hoc agents' claims, tokens and Git refs
// as the standing reconcile does a standing agent's.
func (s *Service) reconcileAdhocClaims(ctx context.Context) {
	rows, err := s.q.ListActiveAdhocAgents(ctx)
	if err != nil {
		s.warn("ad-hoc claims", err)
		return
	}
	for _, a := range rows {
		s.sessionNameDue(a.ID) // makes good what a missed event or a failed read left
		changed, err := s.settleStandingClaims(ctx, a, deref(a.ProjectSlug), deref(a.AgentName))
		if err != nil {
			s.log().Warn("ad-hoc agent claim settle failed", "agent", a.ID, "name", deref(a.AgentName), "error", err)
			continue
		}
		if changed {
			s.bringWorktrees(ctx, a.ID, nil)
		}
		refs, err := s.namedRefs(ctx, a)
		if err != nil {
			s.warn("ad-hoc claims", err)
			continue
		}
		if !holdsToken(a) {
			s.mintToken(ctx, a.ID)
		} else if !sameGitRefsJSON(a.GitRefs, refs) {
			s.syncStandingGitRefs(ctx, a, refs)
		}
	}
	if len(rows) > 0 {
		s.Kick()
	}
}

// adhocWork is the item a start names: the one the agent was created for, else
// the only one assigned to it. Both "" when there is none or a choice.
func (s *Service) adhocWork(ctx context.Context, a store.AgentWorktree) (id, qualifiedID string) {
	if q := deref(a.EntityID); q != "" {
		for _, v := range []*string{a.TicketID, a.EpicID, a.EntityID} {
			if deref(v) != "" {
				return *v, q
			}
		}
	}
	open, err := s.q.ListOpenStandingClaimsByAgent(ctx, a.ID)
	if err != nil || len(open) != 1 {
		return "", ""
	}
	return cmp.Or(deref(open[0].EntityID), open[0].QualifiedID), open[0].QualifiedID
}

func (s *Service) adhocByID(ctx context.Context, id uuid.UUID) (AdhocAgent, error) {
	a, err := s.require(ctx, id)
	if err != nil {
		return AdhocAgent{}, err
	}
	v, err := s.adhocViews(ctx, []store.AgentWorktree{a})
	if err != nil {
		return AdhocAgent{}, err
	}
	return v[0], nil
}

func (s *Service) adhocViews(ctx context.Context, rows []store.AgentWorktree) ([]AdhocAgent, error) {
	plain, err := s.views(ctx, rows)
	if err != nil {
		return nil, err
	}
	out := make([]AdhocAgent, 0, len(rows))
	for i, a := range rows {
		var v AdhocAgent
		spread(&v, plain[i])
		v.CommandID, v.WorkItems = a.CommandID, []AdhocWorkItem{}
		if a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil {
			v.CommandID = nil // nothing runs to attach to
		}
		claims, err := s.q.ListOpenStandingClaimsByAgent(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		for _, c := range claims {
			v.WorkItems = append(v.WorkItems, AdhocWorkItem{QualifiedID: c.QualifiedID, Archetype: c.Archetype, Title: c.Title})
		}
		if a.WorkspaceID != nil {
			w, err := s.workspace(ctx, *a.WorkspaceID)
			if err != nil {
				return nil, err
			}
			if w != nil {
				host := w.Host
				if host == nil {
					host = w.Node
				}
				v.Workspace = AdhocWorkspace{ID: w.ID, WorkspaceID: w.WorkspaceID, RuntimeStatus: enum.Of(apigen.ParseWorkspaceRuntimeStatus, w.RuntimeStatus),
					RuntimeError: w.RuntimeError, Host: host, DaemonConnected: s.daemonLive(w.ID), ImageVersion: s.ImageVersion,
					LeaseID: nil, DaemonVersion: nil, DaemonOutdated: false}
				v.Workspace.DaemonVersion, v.Workspace.DaemonOutdated = s.adhocDaemon(w.ID)
				if w.LeaseID != nil {
					v.Workspace.LeaseID = ptr(w.LeaseID.String())
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}
