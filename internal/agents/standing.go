package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Standing agent constants (qits-4213).
const (
	DefaultStandingSurface       = "project.agent"
	DefaultStandingInitialPrompt = "Run qits help guide to pick up the platform's current guide, then qits work list --assigned-to-me to see the items you hold and resume them with fresh subagents."
	DefaultStandingReconcile     = 2 * time.Minute

	// agentConfigHold is how long after a failed fetch of the agent configuration no first prompt asks again.
	agentConfigHold = 30 * time.Second

	standingGitRefMaxEntries = 500
	standingGitRefMaxLength  = 255
	standingReconcileBy      = "qits-workspaces-reconcile"
)

// closedClaimStatuses matches qits-agents-service ClaimClosures.CLOSED.
// VERIFIED is intentionally NOT closed: wrapper delivery is still running.
var closedClaimStatuses = map[string]bool{
	"DONE":     true,
	"DROPPED":  true,
	"RESOLVED": true,
	"OBSOLETE": true,
}

// isStanding: a project's long-running agent, or a worker (isWorker), which is one in all but its project,
// its token and its end.
func isStanding(a store.AgentWorktree) bool {
	return a.Kind == apigen.AgentKindStanding.String() || isWorker(a)
}

func isClosedClaimStatus(status string) bool {
	return closedClaimStatuses[strings.ToUpper(strings.TrimSpace(status))]
}

func surfaceOrDefault(s *string) string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return DefaultStandingSurface
	}
	return strings.TrimSpace(*s)
}

// StandingGitRefs is a pure function from a standing agent's claims to the
// gitRefs qits-idp states on its token, matching qits-agents-service's
// AgentGitRefs.of byte-for-byte:
//   - Only open claims (released_at == nil) contribute.
//   - TICKET grants refs/heads/ticket/<qid> and refs/heads/ticket/<qid>-*.
//   - EPIC grants refs/heads/epic/<qid> and refs/heads/epic/<qid>-*.
//   - Other archetypes grant nothing.
//   - Blank or invalid qualified IDs (whitespace, control chars, *~^:?[\, .., @{) grant nothing.
//   - Entries longer than 255 chars are skipped.
//   - Sorted, distinct, at most 500 entries.
func StandingGitRefs(claims []store.StandingAgentClaim) []string {
	set := map[string]struct{}{}
	for _, c := range claims {
		if c.ReleasedAt != nil {
			continue
		}
		space := claimBranchSpace(c.Archetype)
		if space == "" || !usableRefSegment(c.QualifiedID) {
			continue
		}
		exact := "refs/heads/" + space + "/" + c.QualifiedID
		pattern := exact + "-*"
		if len(pattern) > standingGitRefMaxLength {
			continue
		}
		set[exact] = struct{}{}
		set[pattern] = struct{}{}
	}
	refs := make([]string, 0, len(set))
	for r := range set {
		refs = append(refs, r)
	}
	sort.Strings(refs)
	if len(refs) > standingGitRefMaxEntries {
		refs = refs[:standingGitRefMaxEntries]
	}
	return refs
}

func claimBranchSpace(archetype string) string {
	switch strings.ToUpper(strings.TrimSpace(archetype)) {
	case "TICKET":
		return "ticket"
	case "EPIC":
		return "epic"
	default:
		return ""
	}
}

func usableRefSegment(qualifiedID string) bool {
	if strings.TrimSpace(qualifiedID) == "" {
		return false
	}
	if strings.Contains(qualifiedID, "..") || strings.Contains(qualifiedID, "@{") {
		return false
	}
	for _, r := range qualifiedID {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) || strings.ContainsRune("*~^:?[\\", r) {
			return false
		}
	}
	return true
}

// standingInitialPrompt returns the configured initialPrompt for surface, or
// DefaultStandingInitialPrompt when the configuration has none. ok is false
// while the configuration cannot be fetched (qits-5154). A failed fetch takes a
// while and the scheduler's pass waits for it, so for agentConfigHold after one
// nobody asks again.
func (s *Service) standingInitialPrompt(ctx context.Context, surface string) (prompt string, ok bool) {
	if s.AgentConfigs == nil {
		return DefaultStandingInitialPrompt, true
	}
	s.mu.Lock()
	held := s.agentConfigHeldUntil.After(s.now())
	s.mu.Unlock()
	if held {
		return "", false
	}
	res, err := s.AgentConfigs.Fetch(ctx)
	if err != nil {
		s.mu.Lock()
		s.agentConfigHeldUntil = s.now().Add(agentConfigHold)
		s.mu.Unlock()
		s.log().Warn("could not fetch agent configuration for a first prompt; the agent starts on a later pass", "surface", surface, "error", err)
		return "", false
	}
	return cmp.Or(strings.TrimSpace(res.Document.InitialPrompt(surface)), DefaultStandingInitialPrompt), true
}

// standingReconcileLoop runs ReconcileStandingAgents on startup and every interval.
func (s *Service) standingReconcileLoop(ctx context.Context) {
	if s.Projects == nil {
		return
	}
	interval := s.Settings.StandingReconcileInterval
	if interval <= 0 {
		interval = DefaultStandingReconcile
	}
	// Startup pass (Wait: use s.StandingReconcileEvery if overridden in tests).
	if s.StandingReconcileEvery > 0 {
		interval = s.StandingReconcileEvery
	}
	s.ReconcileStandingAgents(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.ReconcileStandingAgents(ctx)
		}
	}
}

// ReconcileStandingAgents aligns ACTIVE standing agent rows with project.yml
// declarations from qits-projects, commissions missing project-agent tokens,
// settles open claims against assigned work items, syncs dynamic git-refs to
// qits-idp, and retires agents no longer declared. The claims of the ad-hoc and
// the dispatched agents are settled with them.
//
// One pass runs at a time, in this process (standingLock) and across the two
// of a start-first deploy (LockStandingReconcile): a pass waits for the one
// before it and reads the project list only then (qits-4377). The retirements
// are written in the transaction that holds the database lock, so a pass that
// lost it retires nobody.
func (s *Service) ReconcileStandingAgents(ctx context.Context) {
	if s.Projects == nil {
		return
	}
	s.standingLock.Lock()
	defer s.standingLock.Unlock()
	var retired []store.AgentWorktree
	changed := false
	err := s.tx(ctx, func(locked *store.Queries) error {
		if err := locked.LockStandingReconcile(ctx); err != nil {
			return err
		}
		var err error
		changed, retired, err = s.standingPass(ctx, locked)
		return err
	})
	if err != nil {
		s.log().Warn("standing agent reconcile failed; nothing was retired", "error", err)
		retired = nil
	}
	for _, a := range retired {
		s.releaseRetired(ctx, a)
	}
	s.reconcileWorkClaims(ctx) // outside the transaction: it asks qits-projects once per agent
	s.reconcileWorkerClaims(ctx)
	if changed || len(retired) > 0 {
		s.Kick()
	}
}

// standingPass is one pass under the lock locked's transaction holds. It
// answers whether an agent changed, and the agents it marked REMOVED as they
// were before: the caller releases what they hold once that is committed.
func (s *Service) standingPass(ctx context.Context, locked *store.Queries) (anyChanged bool, retired []store.AgentWorktree, err error) {
	// Read before the project list: a row that appears later is not judged by it.
	existing, err := s.q.ListActiveStandingAgents(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("could not list active standing agents: %w", err)
	}
	projects, err := s.Projects.ListProjects(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("could not list projects: %w", err)
	}
	type agentKey struct{ project, name string }
	declared := map[agentKey]bool{}
	declare := func(proj ProjectDecl, name string) {
		declared[agentKey{proj.Slug, strings.ToLower(name)}] = true
	}

	for _, proj := range projects {
		if proj.Slug = strings.ToLower(strings.TrimSpace(proj.Slug)); proj.Slug == "" {
			continue
		}
		if len(proj.StandingAgents) == 0 {
			continue
		}
		wrapper, err := s.resolveWrapperRepo(ctx, proj.Slug)
		if err != nil || wrapper.Key() == "" {
			s.log().Warn("standing agent reconcile: could not resolve wrapper repository",
				"project", proj.Slug, "error", err)
			// Keep existing agents in this project alive rather than falsely retiring them.
			for _, decl := range proj.StandingAgents {
				declare(proj, strings.TrimSpace(decl.Name))
			}
			continue
		}
		for _, decl := range proj.StandingAgents {
			name := strings.TrimSpace(decl.Name)
			if name == "" {
				continue
			}
			declare(proj, name)
			changed, err := s.reconcileOneStanding(ctx, proj, wrapper, decl)
			if err != nil {
				s.log().Warn("standing agent reconcile failed", "project", proj.Slug, "agent", name, "error", err)
				continue
			}
			anyChanged = anyChanged || changed
		}
	}

	s.reconcileAdhocClaims(ctx)

	// Retire the ACTIVE standing agents no project declares any more.
	for _, a := range existing {
		name := strings.ToLower(deref(a.AgentName))
		if declared[agentKey{strings.ToLower(deref(a.ProjectSlug)), name}] {
			continue
		}
		// Its row may lack the slug, so its project is looked up by the UUID before it is retired.
		if a.ProjectID != nil {
			slug, err := s.Projects.ProjectSlug(ctx, *a.ProjectID)
			if err != nil {
				s.log().Warn("an undeclared standing agent is kept: its project could not be looked up", "agent", a.ID, "project", *a.ProjectID, "error", err)
				continue
			}
			if declared[agentKey{strings.ToLower(slug), name}] {
				continue
			}
		}
		was, ok, err := s.markRetired(ctx, locked, a)
		if err != nil {
			return anyChanged, nil, fmt.Errorf("could not retire standing agent %s: %w", a.ID, err)
		}
		if ok {
			retired = append(retired, was)
		}
	}
	return anyChanged, retired, nil
}

func (s *Service) resolveWrapperRepo(ctx context.Context, slug string) (store.Repository, error) {
	repos, err := s.Projects.Repositories(ctx, slug)
	if err != nil {
		return store.Repository{}, err
	}
	want := strings.ToLower(slug + "-" + slug)
	for _, r := range repos {
		if strings.ToLower(strings.TrimSpace(r.Name)) == want {
			r.ProjectSlug = cmp.Or(r.ProjectSlug, slug)
			return r.Ref(), nil
		}
	}
	return store.Repository{}, nil
}

func (s *Service) reconcileOneStanding(ctx context.Context, proj ProjectDecl, wrapper store.Repository, decl StandingAgentDecl) (bool, error) {
	name := strings.TrimSpace(decl.Name)
	surface := strings.TrimSpace(decl.Surface)
	if surface == "" {
		surface = DefaultStandingSurface
	}
	desc := strings.TrimSpace(decl.Description)
	changed := false
	repoProject, repoName := wrapper.Names()

	row, err := s.q.FindActiveStandingAgentByProjectAndName(ctx, store.FindActiveStandingAgentByProjectAndNameParams{
		ProjectSlug: proj.Slug,
		AgentName:   name,
	})
	projectID := ""
	if isNoRows(err) {
		// The row of an agent without the slug is found by the project's UUID, which a new row holds too.
		if projectID, err = s.projectID(ctx, proj.Slug); err != nil {
			return false, err
		}
		if projectID == "" {
			return false, errors.New("qits-projects lists no project " + proj.Slug + " any more")
		}
		row, err = s.q.FindActiveStandingAgentByProjectAndName(ctx, store.FindActiveStandingAgentByProjectAndNameParams{
			ProjectSlug: proj.Slug,
			ProjectID:   projectID,
			AgentName:   name,
		})
	}
	if isNoRows(err) {
		id := uuid.Must(uuid.NewV7())
		now := s.now()
		row, err = s.q.InsertStandingAgent(ctx, store.InsertStandingAgentParams{
			ID:                id,
			RepositoryID:      wrapper.RepositoryID,
			RepositoryProject: repoProject,
			RepositoryName:    repoName,
			ProjectID:         ptr(projectID),
			ProjectSlug:       ptr(proj.Slug),
			AgentName:         ptr(name),
			Surface:           ptr(surface),
			Description:       ptr(desc),
			Harness:           apigen.AgentHarnessClaude.String(),
			CreatedAt:         now,
			QueuedAt:          &now,
		})
		if err != nil {
			if uniqueViolation(err) {
				row, err = s.q.FindActiveStandingAgentByProjectAndName(ctx, store.FindActiveStandingAgentByProjectAndNameParams{
					ProjectSlug: proj.Slug,
					ProjectID:   projectID,
					AgentName:   name,
				})
			}
			if err != nil {
				return false, err
			}
		} else {
			changed = true
			s.log().Info("created standing project agent", "agent", row.ID, "project", proj.Slug, "name", name, "surface", surface)
		}
	} else if err != nil {
		return false, err
	} else if deref(row.Description) != desc || deref(row.Surface) != surface || deref(row.ProjectSlug) != proj.Slug || !row.Repository().Is(wrapper) {
		if _, err := s.q.UpdateStandingAgentMeta(ctx, store.UpdateStandingAgentMetaParams{
			ID:                row.ID,
			ProjectSlug:       ptr(proj.Slug),
			Surface:           ptr(surface),
			Description:       ptr(desc),
			RepositoryID:      wrapper.RepositoryID,
			RepositoryProject: repoProject,
			RepositoryName:    repoName,
		}); err != nil {
			return false, err
		}
		row.ProjectSlug = ptr(proj.Slug)
		row.Surface = ptr(surface)
		row.Description = ptr(desc)
		row.RepositoryID, row.RepositoryProject, row.RepositoryName = trimmed(&wrapper.RepositoryID), repoProject, repoName
		changed = true
	}

	// Settle open claims against qits-projects before commissioning / syncing git-refs.
	claimsChanged, err := s.settleStandingClaims(ctx, row, proj.Slug, name)
	if err != nil {
		s.log().Warn("standing agent claim settle failed", "agent", row.ID, "project", proj.Slug, "name", name, "error", err)
	}

	if claimsChanged {
		s.bringWorktrees(ctx, row.ID, nil)
	}

	// Commission project-agent token if absent.
	refs, err := s.standingRefs(ctx, row.ID)
	if err != nil {
		return changed, err
	}
	if !holdsToken(row) {
		if s.mintStandingToken(ctx, row.ID, refs) {
			changed = true
		}
	} else if claimsChanged || !sameGitRefsJSON(row.GitRefs, refs) {
		s.syncStandingGitRefs(ctx, row, refs)
	}
	return changed, nil
}

func sameGitRefsJSON(stored *string, refs []string) bool {
	if stored == nil {
		return len(refs) == 0
	}
	var current []string
	if json.Unmarshal([]byte(*stored), &current) != nil {
		return false
	}
	if len(current) != len(refs) {
		return false
	}
	for i := range current {
		if current[i] != refs[i] {
			return false
		}
	}
	return true
}

// settleStandingClaims makes the agent's open claims those of the items qits-projects says it holds. The own
// item of a dispatched agent is none of them.
func (s *Service) settleStandingClaims(ctx context.Context, agent store.AgentWorktree, project, agentName string) (bool, error) {
	// Read before the list: a claim that an event opens while qits-projects answers is not judged by it.
	existingOpen, err := s.q.ListOpenStandingClaimsByAgent(ctx, agent.ID)
	if err != nil {
		return false, err
	}
	var items []WorkItem
	if isWork(agent) || isWorker(agent) {
		items, err = s.Projects.ListHeldWork(ctx, agent.ID)
	} else {
		items, err = s.Projects.ListAssignedWork(ctx, project, agent.ID, agentName)
	}
	if err != nil {
		return false, err
	}
	now := s.now().Truncate(time.Microsecond)
	// openOn are the open claims on the item: the queries' rule, as a claim's qualified id may be none.
	openOn := func(item workids.Ref) (on []store.StandingAgentClaim) {
		for _, c := range existingOpen {
			if workids.RefOf(deref(c.EntityID), c.QualifiedID).Is(item) {
				on = append(on, c)
			}
		}
		return on
	}

	// Completed before anything is written: a claim that holds the item's other id is the item's too, and
	// would be released.
	refs := make([]workids.Ref, len(items))
	for i, item := range items {
		refs[i] = item.ref()
	}
	if refs, err = s.workIDs.Refs(ctx, refs); err != nil {
		return false, err
	}

	seenOpen := map[uuid.UUID]bool{}
	changed := false
	for i, item := range items {
		if isOwnItem(agent, refs[i]) {
			for _, c := range openOn(refs[i]) {
				seenOpen[c.ID] = true
			}
			continue
		}
		if isClosedClaimStatus(item.Status) {
			for _, open := range openOn(refs[i]) {
				seenOpen[open.ID] = true // settled here
				if _, err := s.q.ReleaseStandingClaim(ctx, store.ReleaseStandingClaimParams{
					ID:         open.ID,
					ReleasedAt: &now,
					ReleasedBy: ptr(standingReconcileBy),
					ReleasedOn: ptr(strings.ToUpper(strings.TrimSpace(item.Status))),
				}); err != nil {
					return changed, err
				}
				changed = true
			}
			continue
		}
		held := openOn(refs[i])
		for _, c := range held {
			seenOpen[c.ID] = true
		}
		if len(held) == 0 {
			qid := strings.TrimSpace(item.QualifiedID)
			if qid == "" {
				qid = refs[i].String()
			}
			arch := strings.TrimSpace(item.Archetype)
			if arch == "" {
				arch = "UNKNOWN"
			}
			_, err := s.q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{
				ID:          uuid.Must(uuid.NewV7()),
				AgentID:     agent.ID,
				EntityID:    trimmed(&refs[i].WorkID),
				QualifiedID: qid,
				Archetype:   arch,
				Title:       item.Title,
				ClaimedBy:   ptr(standingReconcileBy),
				ClaimedAt:   now,
			})
			if err != nil && !uniqueViolation(err) {
				return changed, err
			}
			changed = true
			if err == nil && isWork(agent) {
				// Its event was missed, or comes later and finds the claim. A named agent hears by its goal.
				if _, err := s.queueStandingTurn(ctx, agent.ID, "", assignedText("", qid)); err != nil {
					return changed, err
				}
			}
			if err := s.goalDue(ctx, agent, workids.Ref{QualifiedID: qid}, now); err != nil { // its event was missed
				return changed, err
			}
		}
	}

	if slices.ContainsFunc(items, func(w WorkItem) bool { return !isClosedClaimStatus(w.Status) }) {
		if err := s.goalFirst(ctx, agent); err != nil {
			return changed, err
		}
	}

	// Release any open claim no longer assigned to this agent.
	for _, open := range existingOpen {
		if seenOpen[open.ID] {
			continue
		}
		if _, err := s.q.ReleaseStandingClaim(ctx, store.ReleaseStandingClaimParams{
			ID:         open.ID,
			ReleasedAt: &now,
			ReleasedBy: ptr(standingReconcileBy),
			ReleasedOn: nil,
		}); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// mintStandingToken commissions a project-agent token at qits-idp.
func (s *Service) mintStandingToken(ctx context.Context, id uuid.UUID, gitRefs []string) bool {
	if s.Tokens == nil || !edgeConfigured(s.Domain) {
		return false
	}
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found || holdsToken(a) || a.State == apigen.AgentStateRemoved.String() || !isStanding(a) {
		return false
	}
	if gitRefs == nil {
		gitRefs = []string{}
	}
	var tok lifecycle.Token
	project := ""
	if !s.WithoutProject.For(ctx, lifecycle.TokenDeveloper) {
		project, err = s.projectUUID(ctx, a)
	}
	if err == nil {
		tok, err = s.Tokens.CommissionStandingAgent(ctx, id.String(), deref(a.ProjectSlug), project, deref(a.AgentName), gitRefs)
	}
	if err != nil {
		s.log().Warn("could not mint standing agent token; will retry", "agent", id, "project", deref(a.ProjectSlug), "name", deref(a.AgentName), "error", err)
		return false
	}
	refsJSON, _ := json.Marshal(gitRefs)
	stored := false
	err = s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || holdsToken(row) || row.State == apigen.AgentStateRemoved.String() {
			return err
		}
		row.CommissionedTokenID = &tok.ID
		row.CommissionedTokenSubject = &tok.Subject
		row.CommissionedToken = &tok.Value
		row.GitRefs = ptr(string(refsJSON))
		stored = true
		return update(ctx, q, row)
	})
	if err != nil || !stored {
		s.Tokens.Delete(context.WithoutCancel(ctx), tok.ID)
		return false
	}
	return true
}

// syncStandingGitRefs pushes the agent's current claim-derived gitRefs to
// qits-idp outside any DB transaction, logging a warning on failure.
func (s *Service) syncStandingGitRefs(ctx context.Context, agent store.AgentWorktree, refs []string) {
	if !holdsToken(agent) || s.Tokens == nil {
		return
	}
	if refs == nil {
		refs = []string{}
	}
	if err := s.Tokens.SyncTokenGitRefs(ctx, *agent.CommissionedTokenID, refs); err != nil {
		s.log().Warn("could not sync standing agent git-refs to qits-idp", "agent", agent.ID, "token", *agent.CommissionedTokenID, "error", err)
		return
	}
	refsJSON, _ := json.Marshal(refs)
	s.warn("sync git refs", s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, agent.ID)
		if err != nil || !found {
			return err
		}
		row.GitRefs = ptr(string(refsJSON))
		return update(ctx, q, row)
	}))
}

func (s *Service) syncStandingAgentByID(ctx context.Context, agentID uuid.UUID) {
	s.refsLock.Lock()
	defer s.refsLock.Unlock()
	a, found, err := s.getAgent(ctx, agentID)
	if err != nil || !found || !holdsClaims(a) || !holdsToken(a) {
		return
	}
	refs, err := s.agentRefs(ctx, a)
	if err != nil {
		s.log().Warn("could not list open claims for git-refs sync", "agent", agentID, "error", err)
		return
	}
	s.syncStandingGitRefs(ctx, a, refs)
}

// standingRefs is the Git refs a standing agent's token states: those of its
// open claims (StandingGitRefs). nil with the error when they cannot be read.
func (s *Service) standingRefs(ctx context.Context, agentID uuid.UUID) ([]string, error) {
	open, err := s.q.ListOpenStandingClaimsByAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	return StandingGitRefs(open), nil
}

// namedRefs is the Git refs a named agent's token states: standingRefs, and an
// ad-hoc agent's own branch and the branches under it.
func (s *Service) namedRefs(ctx context.Context, a store.AgentWorktree) ([]string, error) {
	refs, err := s.standingRefs(ctx, a.ID)
	if err != nil || !isAdhoc(a) {
		return refs, err
	}
	return append(gitRefsFor(deref(a.WrapperBranch), ""), refs...), nil
}

// markRetired marks an undeclared standing agent REMOVED in q's transaction
// and answers its row as it was; ok = false when it is REMOVED already.
func (s *Service) markRetired(ctx context.Context, q *store.Queries, a store.AgentWorktree) (was store.AgentWorktree, ok bool, err error) {
	row, found, err := lockAgent(ctx, q, a.ID)
	if err != nil || !found || row.State == apigen.AgentStateRemoved.String() {
		return row, false, err
	}
	was = row
	now := s.now()
	row.State = apigen.AgentStateRemoved.String()
	row.RunState = apigen.AgentRunStateStopped.String()
	row.ObsoleteAt = &now
	row.RemovedAt = &now
	row.WaitingSince = nil
	row.PendingText = nil
	clearSaid(&row)
	row.CommissionedTokenID = nil
	row.CommissionedTokenSubject = nil
	row.CommissionedToken = nil
	return was, true, update(ctx, q, row)
}

// releaseRetired stops a retired standing agent's dedicated slot and revokes
// its IDP token. a is its row from before it was retired.
func (s *Service) releaseRetired(ctx context.Context, a store.AgentWorktree) {
	s.log().Info("retired undeclared standing agent", "agent", a.ID, "project", deref(a.ProjectSlug), "name", deref(a.AgentName))
	s.forget(a.ID)
	if a.WorkspaceID != nil && s.Lifecycle != nil {
		if err := s.Lifecycle.Stop(ctx, *a.WorkspaceID, standingReconcileBy); err != nil {
			s.log().Warn("could not stop retired standing agent's slot", "agent", a.ID, "workspace", *a.WorkspaceID, "error", err)
		}
	}
	if token := deref(a.CommissionedTokenID); token != "" && s.Tokens != nil {
		s.Tokens.Delete(context.WithoutCancel(ctx), token)
	}
}

// standingSlotFor finds the standing agent's own dedicated standing=true slot,
// returning nil if it needs a new one created.
func (s *Service) standingSlotFor(ctx context.Context, a store.AgentWorktree) *int64 {
	if a.StartedWorkspaceID != nil {
		if w, err := s.activeWorkspace(ctx, *a.StartedWorkspaceID); err == nil && w != nil && w.Standing && w.Repository().Is(a.Repository()) {
			if s.standingSlotAvailable(ctx, w.ID, a.ID) {
				return &w.ID
			}
		}
	}
	all, err := s.q.ListActiveWorkspacesByRepository(ctx, store.ListActiveWorkspacesByRepositoryParams(a.Repository()))
	if err != nil {
		return nil
	}
	for _, w := range all {
		if !w.Standing || w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() {
			continue
		}
		if own, err := s.q.IsWorkerWorkspace(ctx, w.ID); err != nil || own {
			continue // a worker's, also while it is not placed there
		}
		if s.standingSlotAvailable(ctx, w.ID, a.ID) {
			return &w.ID
		}
	}
	return nil
}

func (s *Service) standingSlotAvailable(ctx context.Context, slotID int64, agentID uuid.UUID) bool {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, slotID)
	if err != nil {
		return false
	}
	for _, o := range live {
		if o.ID != agentID {
			return false
		}
	}
	return true
}

// MeView is the response of GET /workspaces/api/agents/me.
type MeView = apigen.MeDto

// Me looks up the ACTIVE agent matching the caller's token subject.
func (s *Service) Me(ctx context.Context, subject string) (MeView, error) {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return MeView{}, notFound("No active agent matches this credential.")
	}
	a, err := s.q.FindActiveAgentByTokenSubject(ctx, subject)
	if isNoRows(err) {
		return MeView{}, notFound("No active agent matches this credential.")
	}
	if err != nil {
		return MeView{}, err
	}
	kind := a.Kind
	if kind == "" {
		kind = apigen.AgentKindWork.String()
	}
	return MeView{
		ID:       a.ID.String(),
		Kind:     enum.Of(apigen.ParseAgentKind, kind),
		Project:  enum.Or(a.ProjectSlug),
		Name:     enum.Or(a.AgentName),
		EntityID: enum.Or(a.ItemQualifiedID()),
	}, nil
}
