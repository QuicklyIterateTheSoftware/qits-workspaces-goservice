package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The further items of a dispatched agent (qits-5430). An agent dispatched on one item may be assigned
// others, of any project. Each of those is a claim, as an item of a standing agent is, with its Git refs
// and its notices. The agent's own item is never one: its refs are those of the dispatch, and qits-projects
// tells the agent of it by the item. For the items of other projects the agent's daemon makes a worktree
// in each of those projects.

// maxFailedReads is how many agents in a row whose items cannot be read end the reading of a pass:
// qits-projects is away then.
const maxFailedReads = 3

// isWork: an agent dispatched on one item.
func isWork(a store.AgentWorktree) bool { return a.Kind == apigen.AgentKindWork.String() }

// holdsClaims: the agents whose assigned items are claims.
func holdsClaims(a store.AgentWorktree) bool { return isNamed(a) || isWork(a) }

// isOwnItem: the agent was dispatched on the item. An item that has no id in common with the agent's counts
// as its own, for it may be: a second notice cannot be taken back, and a later pass makes a missed claim.
func isOwnItem(a store.AgentWorktree, item workids.Ref) bool {
	if !isWork(a) {
		return false
	}
	own := workids.RefOf(deref(a.WorkID), cmp.Or(deref(a.WorkQualifiedID), deref(a.EntityID)))
	return own.Is(item) || (own.QualifiedID == "" || item.QualifiedID == "") && (own.WorkID == "" || item.WorkID == "")
}

// hearsOf: the agent is told here what happens to the item, for a claim of its.
func hearsOf(a store.AgentWorktree, item workids.Ref) bool {
	return a.State == apigen.AgentStateActive.String() && holdsClaims(a) && !isOwnItem(a, item)
}

// agentRefs is the Git refs the agent's token states.
func (s *Service) agentRefs(ctx context.Context, a store.AgentWorktree) ([]string, error) {
	if !isWork(a) {
		return s.namedRefs(ctx, a)
	}
	claims, err := s.q.ListStandingClaimsByAgent(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	return WorkGitRefs(gitRefsOf(a), deref(a.WrapperBranch), claims), nil
}

// WorkGitRefs is the Git refs of a dispatched agent: those its row has now, without the ones of the claims
// it had, and those of its open claims. A ref of its wrapper branch is the dispatch's and stays, whatever
// is claimed; so does any other that no claim explains.
func WorkGitRefs(now []string, branch string, claims []store.StandingAgentClaim) []string {
	if len(claims) == 0 {
		return now
	}
	claimed := map[string]bool{}
	for _, c := range claims {
		c.ReleasedAt = nil
		for _, r := range StandingGitRefs([]store.StandingAgentClaim{c}) {
			claimed[r] = true
		}
	}
	own := gitRefsFor(branch, "")
	refs := []string{}
	for _, r := range now {
		if !claimed[r] || slices.Contains(own, r) {
			refs = append(refs, r)
		}
	}
	for _, r := range StandingGitRefs(claims) {
		if !slices.Contains(refs, r) {
			refs = append(refs, r)
		}
	}
	return refs
}

// reconcileWorkClaims settles the claims, and the Git refs, of the dispatched agents: what an event that was
// missed, or a qits-idp that did not answer, left.
func (s *Service) reconcileWorkClaims(ctx context.Context) {
	rows, err := s.q.ListActiveWorkAgents(ctx)
	if err != nil {
		s.warn("work agents' claims", err)
		return
	}
	failed := 0
	for _, a := range rows {
		if ctx.Err() != nil {
			return
		}
		changed := false
		if failed < maxFailedReads {
			if changed, err = s.settleStandingClaims(ctx, a, "", ""); err != nil {
				failed++
				s.log().Warn("the items of a dispatched agent could not be settled; its claims stay", "agent", a.ID, "work", a.Item(), "error", err)
			} else {
				failed = 0
			}
		}
		s.settleWorkRefs(ctx, a.ID)
		if changed {
			s.bringWorktrees(ctx, a.ID, nil)
		}
	}
}

// settleWorkRefs gives the agent's token its Git refs when it has others.
func (s *Service) settleWorkRefs(ctx context.Context, id uuid.UUID) {
	s.refsLock.Lock()
	defer s.refsLock.Unlock()
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found || !holdsToken(a) {
		s.warn("work agents' refs", err)
		return // without a token, its mint reads the refs
	}
	refs, err := s.agentRefs(ctx, a)
	if err != nil {
		s.warn("work agents' refs", err)
		return
	}
	if !sameGitRefsJSON(a.GitRefs, refs) {
		s.syncStandingGitRefs(ctx, a, refs)
	}
}

// ownProject is the slug of the project whose checkout the agent works in.
func (s *Service) ownProject(ctx context.Context, a store.AgentWorktree) (string, error) {
	if p := workids.Slug(deref(a.RepositoryProject)); p != "" {
		return p, nil
	}
	p, found, err := s.ProjectOfRepository(ctx, a.Repository().Key())
	if err == nil && (!found || p == "") {
		err = errors.New("the project of the agent's repository is not known")
	}
	return workids.Slug(p), err
}

// otherProjects are the projects, besides the workspace's own, of the items the agent holds. A project's own
// agents (a desk, a room) hold none.
func (s *Service) otherProjects(ctx context.Context, a store.AgentWorktree) ([]string, error) {
	if !holdsClaims(a) {
		return nil, nil
	}
	open, err := s.q.ListOpenStandingClaimsByAgent(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	var of []string
	if isWork(a) {
		of = append(of, workids.ProjectOf(cmp.Or(deref(a.WorkQualifiedID), deref(a.EntityID), deref(a.WorkID))))
	}
	for _, c := range open {
		of = append(of, workids.ProjectOf(c.QualifiedID))
	}
	of = slices.DeleteFunc(of, func(p string) bool { return p == "" })
	if len(of) == 0 {
		return nil, nil
	}
	own, err := s.ownProject(ctx, a)
	if err != nil {
		return nil, err
	}
	slices.Sort(of)
	of = slices.DeleteFunc(slices.Compact(of), func(p string) bool { return p == own })
	return of, nil
}

// projectsToStart is otherProjects for a start, which never waits for them.
func (s *Service) projectsToStart(ctx context.Context, a store.AgentWorktree) []string {
	projects, err := s.otherProjects(ctx, a)
	if err != nil {
		s.log().Warn("the other projects of an agent's items could not be told; it starts without their worktrees", "agent", a.ID, "error", err)
	}
	return projects
}

// bringWorktrees has the daemon of an agent that is up make its worktrees in the projects of its items,
// when one is in neither sent, which its start named, nor among those the daemon said are there. The daemon
// clones, so nobody waits for it. What fails, the agent's next start makes. A standing agent, a worker too, gets none: it
// makes its own with `qits worktree take`, and its daemon always answers that there are none.
func (s *Service) bringWorktrees(ctx context.Context, id uuid.UUID, sent []string) {
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found || halted(a) || isStanding(a) || a.WorkspaceID == nil || !s.isStarted(id) || !s.daemonLive(*a.WorkspaceID) ||
		s.daemonSeen(*a.WorkspaceID).noProjects {
		s.warn("worktrees", err)
		return
	}
	projects, err := s.otherProjects(ctx, a)
	if err != nil {
		s.log().Warn("the other projects of an agent's items could not be told; its next start brings their worktrees", "agent", id, "error", err)
		return
	}
	s.mu.Lock()
	there := s.worktreesIn[id]
	s.mu.Unlock()
	if !slices.ContainsFunc(projects, func(p string) bool { return !slices.Contains(sent, p) && !slices.Contains(there, p) }) {
		return
	}
	rowID, base := *a.WorkspaceID, s.background()
	st := s.state()
	st.starts.Add(1)
	go func() {
		defer st.starts.Add(-1)
		s.projectsOn(base, rowID, id, projects)
	}()
}

// projectsOn asks the daemon for the agent's worktrees in the projects, and keeps which are there.
func (s *Service) projectsOn(ctx context.Context, rowID int64, id uuid.UUID, projects []string) {
	log := s.log().With("workspace", rowID, "agent", id, "projects", projects)
	a, err := s.call(ctx, rowID, http.MethodPut, daemonhost.AgentPath(id, daemonhost.VerbProjects), nil, map[string][]string{"projects": projects})
	switch {
	case ctx.Err() != nil:
		return
	case err != nil:
		log.Warn("an agent's worktrees in other projects could not be asked for; its next start brings them", "error", err)
		return
	case daemonhost.UnknownAgent(a):
		log.Info("the daemon does not know the agent; its next start brings its worktrees in other projects")
		return
	case a.Status == http.StatusNotFound || a.Status == http.StatusMethodNotAllowed:
		// An older daemon: it refuses the method before it looks at the path.
		s.mu.Lock()
		d := s.daemons[rowID]
		first := !d.noProjects
		d.noProjects = true // until it connects again
		s.daemons[rowID] = d
		s.mu.Unlock()
		if first {
			log.Info("the workspace's daemon makes no worktrees in other projects; it is not asked again")
		}
		return
	case a.Status < 200 || a.Status >= 300:
		log.Warn("a daemon did not make an agent's worktrees in other projects; its next start brings them", "status", a.Status,
			"detail", cut(string(a.Body), 500))
		return
	}
	var answer struct {
		Worktrees []struct {
			ProjectSlug string `json:"projectSlug"`
		} `json:"worktrees"`
	}
	if err := json.Unmarshal(a.Body, &answer); err != nil {
		log.Warn("a daemon's answer on an agent's worktrees in other projects could not be read", "error", err)
		return
	}
	var there, missing []string
	for _, p := range projects {
		if slices.ContainsFunc(answer.Worktrees, func(w struct {
			ProjectSlug string `json:"projectSlug"`
		}) bool {
			return workids.Slug(w.ProjectSlug) == p
		}) {
			there = append(there, p)
		} else {
			missing = append(missing, p)
		}
	}
	s.mu.Lock()
	s.worktreesIn[id] = there
	s.mu.Unlock()
	if len(missing) > 0 {
		log.Warn("an agent has no worktree yet in some projects of its items; its daemon still makes it, or says why not", "missing", missing)
		return
	}
	log.Info("an agent has its worktrees in other projects")
}

// heldItems is what an agent holds at qits-projects, asked before something ends it (qits-5577).
type heldItems struct {
	known bool   // false: qits-projects did not say
	open  string // an item that is not at an end, its own one too; "" for none
	// claims are the agent's open claims from before the question.
	claims []uuid.UUID
}

// mayEnd: the agent holds nothing that is still worked on. Without an answer it may hold something, so
// nothing ends it.
func (h heldItems) mayEnd() bool { return h.known && h.open == "" }

func (h heldItems) String() string {
	if !h.known {
		return "qits-projects did not say what items it holds"
	}
	return "it holds " + h.open + ", which is not closed"
}

// keptByItems is an answer that keeps an agent, and until when it is not asked again.
type keptByItems struct {
	heldItems
	until time.Time
}

// keptByItemsFor is how long such an answer counts, as a pass comes every few seconds.
const keptByItemsFor = time.Minute

// heldItemsOf asks qits-projects what the agent holds, never in a transaction. The open claims do not tell:
// they stay at VERIFIED, and one is missing while its event is late. The answer that an agent holds nothing
// open is never kept, for the agent is ended on it.
func (s *Service) heldItemsOf(ctx context.Context, a store.AgentWorktree) heldItems {
	now := s.now()
	s.mu.Lock()
	for id, k := range s.keptByItems {
		if !k.until.After(now) {
			delete(s.keptByItems, id)
		}
	}
	kept, ok := s.keptByItems[a.ID]
	s.mu.Unlock()
	if ok {
		return kept.heldItems
	}
	h, err := s.askHeldItems(ctx, a)
	if err != nil && ctx.Err() == nil {
		s.log().Warn("the items of an agent could not be read; nothing ends it until they are", "agent", a.ID, "work", a.Item(), "error", err)
	}
	if !h.mayEnd() && ctx.Err() == nil {
		s.mu.Lock()
		s.keptByItems[a.ID] = keptByItems{h, now.Add(keptByItemsFor)}
		s.mu.Unlock()
	}
	return h
}

func (s *Service) askHeldItems(ctx context.Context, a store.AgentWorktree) (heldItems, error) {
	if s.Projects == nil {
		return heldItems{}, errors.New("this service has no qits-projects")
	}
	claims, err := s.q.ListOpenStandingClaimsByAgent(ctx, a.ID)
	if err != nil {
		return heldItems{}, err
	}
	items, err := s.Projects.ListHeldWork(ctx, a.ID)
	if err != nil {
		return heldItems{}, err
	}
	h := heldItems{known: true}
	for _, c := range claims {
		h.claims = append(h.claims, c.ID)
	}
	for _, item := range items {
		if !atAnEnd(item.Status) {
			h.open = item.ref().String()
			break
		}
	}
	return h, nil
}

// claimedSince: the agent has an open claim from after h was asked. For the transaction that ends the agent.
func claimedSince(ctx context.Context, q *store.Queries, id uuid.UUID, h heldItems) (bool, error) {
	claims, err := q.ListOpenStandingClaimsByAgent(ctx, id)
	return slices.ContainsFunc(claims, func(c store.StandingAgentClaim) bool { return !slices.Contains(h.claims, c.ID) }), err
}

// HoldsOpenItem: the agent holds an item that is still worked on, or it is not known whether it does. A
// release of its branch does not end it then; a later pass does, once it holds none.
func (s *Service) HoldsOpenItem(ctx context.Context, a store.AgentWorktree) bool {
	return !s.heldItemsOf(ctx, a).mayEnd()
}
