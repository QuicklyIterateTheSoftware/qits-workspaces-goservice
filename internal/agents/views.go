package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Agent is the Java AgentDto, its fields in its order. Admin: its token holds
// qits:admin-agent (qits-5065).
type Agent = apigen.AgentDto

// Branch is a branch the agent pushed.
type Branch = apigen.Branch

// Attention is what an agent needs a person for.
type Attention = apigen.Attention

// WaitView is the Java WaitView: an open wait of the agent.
type WaitView = apigen.WaitView

// waitView is WaitView.of(AgentWaits.view(w)): an unreadable selection is
// its text.
func waitView(w store.AgentWait) WaitView {
	v := WaitView{ID: w.ID.String(), Label: w.Label, State: enum.Of(apigen.ParseAgentWaitState, w.State), CreatedAt: stamp(&w.CreatedAt),
		ExpiresAt: stamp(w.ExpiresAt), MatchedEventID: w.MatchedEventID, ClosedAt: stamp(w.ClosedAt),
		SubjectKind: enum.Ptr(apigen.ParseWaitSubjectKind, w.SubjectKind), SubjectRef: w.SubjectRef,
		SubjectQualifiedID: w.SubjectQualifiedID, SubjectProjectSlug: w.SubjectProjectSlug, TargetStates: targetStatesOf(w.TargetStates),
		SubjectState: w.SubjectState, SubjectStateAt: stamp(w.SubjectStateAt), SubjectExpectedBy: stamp(w.SubjectExpectedBy),
		SubjectError: w.SubjectError, BrokenReason: w.BrokenReason, Selection: json.RawMessage("null"),
		AgentID: nil, Work: deref(w.WorkQualifiedID)}
	if w.AgentID != nil {
		v.AgentID = ptr(w.AgentID.String())
	}
	if w.Selection != nil {
		if json.Valid([]byte(*w.Selection)) {
			v.Selection = json.RawMessage(*w.Selection)
		} else {
			raw, _ := json.Marshal(*w.Selection)
			v.Selection = raw
		}
	}
	return v
}

// stamp is a time as every other field of an agent has it, null for none.
func stamp(t *time.Time) json.RawMessage {
	raw, _ := json.Marshal(t) // a stored time does not fail
	return raw
}

// targetStatesOf is Java AgentWaits.targetStatesOf: the stored JSON array,
// nil when none is stored, empty when it cannot be read.
func targetStatesOf(stored *string) []string {
	if stored == nil {
		return nil
	}
	var raw []any
	if json.Unmarshal([]byte(*stored), &raw) != nil {
		return []string{}
	}
	out := []string{}
	for _, v := range raw {
		switch t := v.(type) {
		case string:
			out = append(out, t)
		default:
			b, _ := json.Marshal(t)
			out = append(out, string(b))
		}
	}
	return out
}

type phaseReading struct {
	phase  *string
	since  *time.Time
	detail *string
}

// phaseOf is Java AgentPhases.of: how far an agent's start has come.
func phaseOf(a store.AgentWorktree, slot *store.Workspace, daemonConnected, startedHere bool, activity *string) phaseReading {
	if a.State == apigen.AgentStateRemoved.String() || (a.RunState != apigen.AgentRunStateQueued.String() && a.RunState != apigen.AgentRunStateRunning.String()) {
		return phaseReading{}
	}
	if a.RunState == apigen.AgentRunStateQueued.String() {
		queued := a.CreatedAt
		if a.QueuedAt != nil {
			queued = *a.QueuedAt
		}
		return phaseReading{phase: ptr(apigen.AgentPhaseQueued.String()), since: &queued}
	}
	if slot != nil && slot.RuntimeStatus == apigen.WorkspaceRuntimeStatusQueued.String() {
		since := a.PlacedAt
		if slot.QueuedAt != nil {
			since = slot.QueuedAt
		}
		return phaseReading{phase: ptr(apigen.AgentPhaseQueued.String()), since: since, detail: slotDetail(slot)}
	}
	if slot != nil && slot.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && slot.LeaseID == nil && !daemonConnected &&
		a.PendingText == nil && !alwaysPlaced(a) && slot.QueuedAt == nil && (!awaitsFirstStart(a) || blockedByAnother(a)) {
		// Its workspace stopped under it and nothing starts it until a turn arrives (qits-4237), but for
		// an agent that never ran, unless its item is blocked (qits-5463). With queued_at a start of it waits (qits-5432).
		// One whose start failed is started again too (qits-5949), and the agent's startRefusal says so.
		return phaseReading{}
	}
	if slot == nil || slot.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || !daemonConnected {
		r := phaseReading{phase: ptr(apigen.AgentPhaseProvisioning.String()), since: a.PlacedAt}
		if slot != nil {
			r.detail = slotDetail(slot)
		}
		return r
	}
	if a.StartedAt != nil {
		return phaseReading{phase: ptr(apigen.AgentPhaseReady.String()), since: a.StartedAt}
	}
	if a.PlacedAt == nil && (startedHere || activity != nil) {
		return phaseReading{phase: ptr(apigen.AgentPhaseReady.String())}
	}
	return phaseReading{phase: ptr(apigen.AgentPhaseStarting.String()), since: a.PlacedAt}
}

func slotDetail(w *store.Workspace) *string {
	if w.RuntimeError == nil || strings.TrimSpace(*w.RuntimeError) == "" {
		return nil
	}
	return w.RuntimeError
}

// slotOf is Java AgentSlots.of for a TARGET slot.
func slotOf(a store.AgentWorktree, w *store.Workspace) string {
	if a.State == apigen.AgentStateRemoved.String() {
		return apigen.AgentSlotNone.String()
	}
	if a.WorkspaceID == nil {
		if a.RunState == apigen.AgentRunStateQueued.String() {
			return apigen.AgentSlotQueued.String()
		}
		return apigen.AgentSlotNone.String()
	}
	switch {
	case w == nil, w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String():
		return apigen.AgentSlotNone.String()
	case w.RuntimeStatus == apigen.WorkspaceRuntimeStatusQueued.String():
		return apigen.AgentSlotQueued.String()
	case w.LeaseID != nil && w.Adhoc, placedOnNodes(w):
		return apigen.AgentSlotHeld.String()
	}
	return apigen.AgentSlotNone.String()
}

// placedOnNodes: the workspace lives on nodes-control and has its container. It holds a
// place with no lease and no target (qits-5341); one that gave its container up holds none.
func placedOnNodes(w *store.Workspace) bool {
	return w.Home != nil && *w.Home == apigen.WorkspaceHomeNodes.String() && w.ContainerID != nil
}

// waitingOn is Java AgentWaits.WaitingOn: an agent's open waits' labels and
// the oldest one's creation.
type waitingOn struct {
	labels string
	since  time.Time
}

// maxLabel is Java AgentWaits.MAX_LABEL.
const maxLabel = 200

// joinLabels joins what an agent waits on, bounded as Java bounds it.
func joinLabels(labels, more string) string {
	if labels != "" {
		more = labels + "; " + more
	}
	return bounded(more, 4*maxLabel)
}

func waitingOnOf(open []store.AgentWait) map[uuid.UUID]waitingOn {
	labels := map[uuid.UUID][]string{}
	since := map[uuid.UUID]time.Time{}
	for _, w := range open {
		if w.AgentID == nil {
			continue
		}
		id := *w.AgentID
		labels[id] = append(labels[id], w.Label)
		if s, ok := since[id]; !ok || w.CreatedAt.Before(s) {
			since[id] = w.CreatedAt
		}
	}
	out := map[uuid.UUID]waitingOn{}
	for id, l := range labels {
		out[id] = waitingOn{labels: bounded(strings.Join(l, "; "), 4*maxLabel), since: since[id]}
	}
	return out
}

// views are the rows as the API answers them: their pushed branches, open
// waits, slot and phase read once for all of them.
func (s *Service) views(ctx context.Context, rows []store.AgentWorktree) ([]Agent, error) {
	out := make([]Agent, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, len(rows))
	var slotIDs []int64
	for i, a := range rows {
		ids[i] = a.ID
		if a.WorkspaceID != nil {
			slotIDs = append(slotIDs, *a.WorkspaceID)
		}
	}
	repositories := map[string]twin{}
	repository := func(r store.Repository) twin {
		v, known := repositories[r.Key()]
		if !known {
			v = s.twins.repository(ctx, r.Key())
			repositories[r.Key()] = v
		}
		return v
	}
	pushed := map[uuid.UUID][]Branch{}
	branches, err := s.q.ListAgentBranchesOfAgents(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, b := range branches {
		repo := repository(b.Repository())
		pushed[b.AgentID] = append(pushed[b.AgentID], Branch{RepositoryName: repo.value,
			RepositoryProjectSlug: repo.project, RepositoryGone: enum.Set(repo.gone), Branch: b.Branch, Sha: b.Sha, PushedAt: ptr(b.PushedAt)})
	}
	open, err := s.q.ListOpenWaitsOfAgents(ctx, ids)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(open, func(i, j int) bool { return open[i].CreatedAt.Before(open[j].CreatedAt) })
	on := waitingOnOf(open)
	waits := map[uuid.UUID][]WaitView{}
	for _, w := range open {
		if w.AgentID != nil {
			waits[*w.AgentID] = append(waits[*w.AgentID], waitView(w))
		}
	}
	slots := map[int64]*store.Workspace{}
	if len(slotIDs) > 0 {
		ws, err := s.q.ListActiveWorkspacesByIDs(ctx, slotIDs)
		if err != nil {
			return nil, err
		}
		for i := range ws {
			slots[ws[i].ID] = &ws[i]
		}
	}
	goals := map[uuid.UUID]time.Time{}
	if s.Settings.Goals {
		due, err := s.q.ListAgentGoalsDue(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, g := range due {
			goals[g.AgentID] = g.Since
		}
	}
	transitions := map[uuid.UUID]*store.AgentTransition{}
	if trs, err := s.q.ListAgentTransitionsByAgents(ctx, ids); err != nil {
		return nil, err
	} else {
		for i := range trs {
			transitions[trs[i].SourceAgentID] = &trs[i]
		}
	}
	connected := map[int64]bool{}
	for id := range slots {
		connected[id] = s.daemonLive(id)
	}
	for _, a := range rows {
		var reported *string
		if a.State != apigen.AgentStateRemoved.String() {
			if st, ok := s.reportedOf(a); ok {
				reported = &st
			}
		}
		var slot *store.Workspace
		live := false
		if a.WorkspaceID != nil {
			slot = slots[*a.WorkspaceID]
			live = connected[*a.WorkspaceID]
		}
		ph := phaseOf(a, slot, live, s.isStarted(a.ID), reported)
		repo := repository(a.Repository())
		v := Agent{
			AgentID: a.ID.String(), WorkspaceRowID: a.WorkspaceID, RepositoryName: repo.value,
			RepositoryProjectSlug: repo.project, RepositoryGone: enum.Set(repo.gone),
			EntityID: a.ItemQualifiedID(), WrapperBranch: deref(a.WrapperBranch),
			Branches: pushed[a.ID], State: enum.Of(apigen.ParseAgentState, a.State), RunState: enum.Of(apigen.ParseAgentRunState, a.RunState), Admin: a.AdminAgent, Harness: harnessOrDefault(a.Harness), HarnessPinned: a.HarnessPinned, SessionID: a.SessionID,
			EntityTitle: a.EntityTitle, EntityStatus: a.EntityStatus, EntityBlocked: a.EntityBlocked,
			Activity: enum.Ptr(apigen.ParseAgentActivityState, reported), WaitingSince: a.WaitingSince, LastActivityAt: a.LastActivityAt,
			MessageUnheard: enum.Set(a.PendingText != nil),
			CreatedAt:      a.CreatedAt, ObsoleteAt: a.ObsoleteAt, RemovedAt: a.RemovedAt,
			StartRefusal: a.StartRefusal, StartRefusedAt: a.StartRefusedAt, Waits: waits[a.ID],
			BlockedAt: a.BlockedAt, DeskAskedAt: a.DeskAskedAt,
			Phase: enum.Ptr(apigen.ParseAgentPhase, ph.phase), PhaseSince: ph.since, PhaseDetail: ph.detail, Slot: enum.Of(apigen.ParseAgentSlot, slotOf(a, slot)),
			WaitingOn: nil, WaitingOnSince: nil, Attention: nil, WaitsForQuota: quotaWaitView(a), SessionName: shownSessionName(a),
		}
		v.TokenRenewal = s.tokenRenewalView(a, slot)
		if slot != nil {
			v.AgentConfigurationError = enum.Or(slot.AgentConfigurationError)
		}
		if saidStands(a) {
			v.MessageHeldReason = enum.Or(a.SaidHeldReason)
		}
		if since, due := goals[a.ID]; due && getsGoals(a) {
			v.GoalDueSince = &since
		}
		if isAdhoc(a) {
			v.Adhoc, v.DisplayName, v.StartedBy, v.Removal, v.Transition = enum.Set(true), displayName(a), enum.Or(a.StartedBy), removalView(a), transitionView(transitions[a.ID])
			if slot != nil {
				v.Leader, v.Host = enum.Or(slot.Leader), cmp.Or(enum.Or(slot.Host), enum.Or(slot.Node))
			}
		}
		if holdsNoItem(a) {
			v.Kind = enum.Of(apigen.ParseAgentKind, a.Kind)
			v.Name = enum.Or(a.AgentName)
			v.ProjectSlug = enum.Or(a.ProjectSlug)
			v.Surface = enum.Or(a.Surface)
		}
		if v.Branches == nil {
			v.Branches = []Branch{}
		}
		if v.Waits == nil {
			v.Waits = []WaitView{}
		}
		if w, ok := on[a.ID]; ok {
			since := w.since
			v.WaitingOn, v.WaitingOnSince = &w.labels, &since
		}
		if label := cmp.Or(s.UnheardLabel(a), s.adhocUnheardLabel(a)); label != "" {
			since := a.WaitingSince
			if a.SaidFirstAt != nil {
				since = a.SaidFirstAt
			}
			if v.WaitingOnSince == nil || since.Before(*v.WaitingOnSince) {
				v.WaitingOnSince = since
			}
			v.WaitingOn = ptr(joinLabels(deref(v.WaitingOn), label))
		}
		if a.AttentionCode != nil && a.State == apigen.AgentStateActive.String() {
			v.Attention = &Attention{Code: enum.Of(apigen.ParseAttentionCode, *a.AttentionCode), Reason: a.AttentionReason, Since: a.AttentionSince, WaitID: nil}
			if a.AttentionWaitID != nil {
				v.Attention.WaitID = ptr(a.AttentionWaitID.String())
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// spread puts the fields of an agent into an answer that has them beside its
// own: the document's allOf, which the generated types do not embed.
func spread(into any, a Agent) {
	to, from := reflect.ValueOf(into).Elem(), reflect.ValueOf(a)
	for i := range from.NumField() {
		to.FieldByName(from.Type().Field(i).Name).Set(from.Field(i))
	}
}

func (s *Service) view(ctx context.Context, a store.AgentWorktree) (Agent, error) {
	v, err := s.views(ctx, []store.AgentWorktree{a})
	if err != nil {
		return Agent{}, err
	}
	return v[0], nil
}

// --- the reads -------------------------------------------------------------------------------

// Get is one agent.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (Agent, error) {
	a, err := s.require(ctx, id)
	if err != nil {
		return Agent{}, err
	}
	return s.view(ctx, a)
}

// ListFilter is the optional filters and pagination of Search.
type ListFilter struct {
	WorkID      *string
	WorkspaceID *int64
	State       *string
	Kind        *string
	Harness     *string
	ProjectID   string
	Query       string
	Limit       *int
	Offset      *int
}

// ListPage is the answer of Search: the page of agents and, when Limit was set, whether more exist.
type ListPage struct {
	Agents  []Agent
	HasMore *bool
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func likePattern(raw string) *string {
	q := strings.TrimSpace(raw)
	if q == "" {
		return nil
	}
	return ptr("%" + likeEscaper.Replace(q) + "%")
}

// List are the agents, newest first, each filter optional; projectID keeps
// those of that project.
func (s *Service) List(ctx context.Context, workID *string, workspaceID *int64, state *string, projectID string) ([]Agent, error) {
	page, err := s.Search(ctx, ListFilter{WorkID: workID, WorkspaceID: workspaceID, State: state, ProjectID: projectID})
	return page.Agents, err
}

// Search lists agents matching f, newest first, with optional project filtering and pagination.
func (s *Service) Search(ctx context.Context, f ListFilter) (ListPage, error) {
	in := store.SearchAgentsParams{
		ByWork:        f.WorkID != nil,
		WorkspaceID:   f.WorkspaceID,
		State:         f.State,
		Kind:          f.Kind,
		Harness:       f.Harness,
		SearchPattern: likePattern(f.Query),
	}
	if f.WorkID != nil {
		work, err := s.workRef(ctx, *f.WorkID)
		if err != nil {
			return ListPage{}, err
		}
		in.QualifiedID, in.WorkID = work.QualifiedID, work.WorkID
	}
	wanted := strings.TrimSpace(f.ProjectID)
	if wanted == "" {
		if f.Limit != nil {
			lim := int32(*f.Limit + 1)
			in.RowLimit = &lim
		}
		if f.Offset != nil && *f.Offset > 0 {
			off := int32(*f.Offset)
			in.RowOffset = &off
		}
	}
	rows, err := s.q.SearchAgents(ctx, in)
	if err != nil {
		return ListPage{}, err
	}
	nameItems(rows, workids.Ref{QualifiedID: in.QualifiedID, WorkID: in.WorkID})
	if wanted != "" {
		project, err := s.projectNamed(ctx, projectRefOf(wanted, ""))
		if err != nil {
			s.log().Warn("the project's slug could not be read; the list leaves its agents out", "project", wanted, "error", err)
		}
		type repoCheck struct {
			found bool
			slug  string
			err   error
		}
		repos := map[string]repoCheck{}
		kept := rows[:0]
		if project.slug != "" {
			for _, a := range rows {
				if a.ProjectSlug != nil && workids.Slug(*a.ProjectSlug) == project.slug {
					kept = append(kept, a)
					continue
				}
				key := a.Repository().Key()
				if key == "" {
					continue
				}
				res, seen := repos[key]
				if !seen {
					if s.Repositories != nil {
						r, found, err := s.Repositories.Find(ctx, key)
						res = repoCheck{found: found, slug: r.ProjectSlug, err: err}
					}
					repos[key] = res
				}
				if res.err != nil {
					s.log().Warn("the project of an agent's repository could not be read; the list leaves the agent out", "agent", a.ID, "error", res.err)
					continue
				}
				if res.found {
					if project.slug == workids.Slug(res.slug) {
						kept = append(kept, a)
					}
					continue
				}
				if a.RepositoryProject != nil && workids.Slug(*a.RepositoryProject) == project.slug {
					kept = append(kept, a)
				}
			}
		}
		rows = kept
		if f.Offset != nil && *f.Offset > 0 {
			if *f.Offset >= len(rows) {
				rows = nil
			} else {
				rows = rows[*f.Offset:]
			}
		}
	}
	var hasMore *bool
	if f.Limit != nil {
		more := len(rows) > *f.Limit
		if more {
			rows = rows[:*f.Limit]
		}
		hasMore = &more
	}
	list, err := s.views(ctx, rows)
	if err != nil {
		return ListPage{}, err
	}
	return ListPage{Agents: list, HasMore: hasMore}, nil
}

// ListLiveInWorkspace are the live agents of a workspace row, oldest first.
func (s *Service) ListLiveInWorkspace(ctx context.Context, rowID int64) ([]Agent, error) {
	w, err := s.workspace(ctx, rowID)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, notFound("Workspace not found: " + itoa(rowID))
	}
	rows, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil {
		return nil, err
	}
	return s.views(ctx, rows)
}

// agentsOfWorks are every agent of these work items, each named by either id, newest first.
func (s *Service) agentsOfWorks(ctx context.Context, works []string) ([]store.AgentWorktree, error) {
	refs, err := s.workRefs(ctx, works)
	if err != nil {
		return nil, err
	}
	in := store.ListAgentsByWorksParams{QualifiedIds: []string{}, WorkIds: []string{}, BareWorkIds: []string{}}
	for _, r := range refs {
		switch {
		case r.QualifiedID == "":
			in.BareWorkIds = append(in.BareWorkIds, r.WorkID)
		default:
			in.QualifiedIds = append(in.QualifiedIds, r.QualifiedID)
			if r.WorkID != "" {
				in.WorkIds = append(in.WorkIds, r.WorkID)
			}
		}
	}
	rows, err := s.q.ListAgentsByWorks(ctx, in)
	nameItems(rows, refs...)
	return rows, err
}

// nameItems gives the rows that lack their item's qualified id the one of refs, by which they were asked
// for: an agent dispatched while qits-projects was away has none until the background pass fills it.
func nameItems(rows []store.AgentWorktree, refs ...workids.Ref) {
	for i := range rows {
		a := &rows[i]
		if a.ItemQualifiedID() != nil || deref(a.WorkID) == "" {
			continue
		}
		for _, r := range refs {
			if r.QualifiedID != "" && strings.EqualFold(r.WorkID, *a.WorkID) {
				a.WorkQualifiedID = &r.QualifiedID
			}
		}
	}
}

// Referencing are every agent of these work items, newest first.
func (s *Service) Referencing(ctx context.Context, workIDs []string) ([]Agent, error) {
	if len(workIDs) == 0 {
		return []Agent{}, nil
	}
	rows, err := s.agentsOfWorks(ctx, workIDs)
	if err != nil {
		return nil, err
	}
	return s.views(ctx, rows)
}

// ActiveProcessOf is the technical process narrating the agent's workspace
// now: "" when none, or when the agent has no workspace.
func (s *Service) ActiveProcessOf(ctx context.Context, id uuid.UUID) (string, error) {
	a, err := s.require(ctx, id)
	if err != nil {
		return "", err
	}
	if a.WorkspaceID == nil {
		return "", nil
	}
	return s.ActiveProcess(*a.WorkspaceID), nil
}

// ProjectsOfWork are the projects of every agent of the work item, whatever
// its state: the set a delivery or a mark can touch. "" stands for a
// project that cannot be named.
func (s *Service) ProjectsOfWork(ctx context.Context, workID string) ([]string, error) {
	rows, err := s.agentsOfWorks(ctx, []string{workID})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, a := range rows {
		if seen[a.Repository().Key()] {
			continue
		}
		seen[a.Repository().Key()] = true
		project, _, err := s.ProjectOfRepository(ctx, a.Repository().Key())
		if err != nil {
			s.log().Warn("the project of an agent's repository could not be read; it counts as unknown", "agent", a.ID, "error", err)
		}
		out = append(out, project)
	}
	return out, nil
}

// ProjectOfWorkItem is the work item's project as desk.InProject takes it:
// found = false for an item it does not know.
func (s *Service) ProjectOfWorkItem(ctx context.Context, workID string) (string, bool, error) {
	if s.Projects == nil {
		return "", false, errors.New("qits-projects is not configured")
	}
	w, found, err := s.Projects.WorkItem(ctx, workID)
	return cmp.Or(w.ProjectSlug, w.ProjectID), found, err
}

// ProjectOfAgent is the project's slug of an agent's repository: found = false for
// an unknown agent, "" when the project cannot be named.
func (s *Service) ProjectOfAgent(ctx context.Context, id uuid.UUID) (string, bool, error) {
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found {
		return "", found, err
	}
	project, _, err := s.ProjectOfRepository(ctx, a.Repository().Key())
	if err != nil {
		s.log().Warn("the project of an agent's repository could not be read; it counts as unknown", "agent", id, "error", err)
	}
	return project, true, nil
}

// ProjectOfRepository is the slug of a repository's project: found = false for
// an unknown repository; an error when the githost did not answer.
func (s *Service) ProjectOfRepository(ctx context.Context, repositoryID string) (string, bool, error) {
	if s.Repositories == nil {
		return "", false, nil
	}
	r, found, err := s.Repositories.Find(ctx, repositoryID)
	return r.ProjectSlug, found, err
}

// projectSlugOf is the slug of a repository's project for an event, nil when it cannot be named.
func (s *Service) projectSlugOf(ctx context.Context, repositoryID string) *string {
	if repositoryID == "" || s.Repositories == nil {
		return nil
	}
	r, found, err := s.Repositories.Find(ctx, repositoryID)
	if err != nil || !found || r.ProjectSlug == "" {
		return nil
	}
	return &r.ProjectSlug
}

// isRepositoryOf tells whether a repository is of the project, by the slug (projectNamed).
func (s *Service) isRepositoryOf(ctx context.Context, repositoryID string, project projectRef) (bool, error) {
	if s.Repositories == nil || project.slug == "" {
		return false, nil
	}
	r, found, err := s.Repositories.Find(ctx, repositoryID)
	return found && project.slug == workids.Slug(r.ProjectSlug), err
}

func harnessOrDefault(raw string) apigen.AgentHarness {
	if h, err := apigen.ParseAgentHarness(raw); err == nil {
		return h
	}
	return apigen.AgentHarnessClaude
}
