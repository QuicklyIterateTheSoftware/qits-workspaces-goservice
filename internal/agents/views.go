package agents

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Agent is the Java AgentDto, its fields in its order. Admin: its token holds
// qits:admin-agent (qits-5065).
type Agent struct {
	AgentID        string     `json:"agentId"`
	WorkspaceRowID *int64     `json:"workspaceRowId"`
	RepositoryID   string     `json:"repositoryId"`
	RepositoryName *string    `json:"repositoryName,omitempty"`
	WorkID         string     `json:"workId"`
	EntityID       *string    `json:"entityId"`
	TicketID       *string    `json:"ticketId"`
	EpicID         *string    `json:"epicId"`
	WrapperBranch  string     `json:"wrapperBranch"`
	Branches       []Branch   `json:"branches"`
	State          string     `json:"state"`
	RunState       string     `json:"runState"`
	Admin          bool       `json:"admin"`
	Harness        string     `json:"harness"`
	SessionID      *string    `json:"sessionId"`
	EntityTitle    *string    `json:"entityTitle"`
	EntityStatus   *string    `json:"entityStatus"`
	EntityBlocked  *bool      `json:"entityBlocked"`
	Activity       *string    `json:"activity"`
	WaitingSince   *time.Time `json:"waitingSince"`
	WaitingOn      *string    `json:"waitingOn"`
	WaitingOnSince *time.Time `json:"waitingOnSince"`
	// MessageUnheard: a message for the agent was not heard yet, whatever it does.
	MessageUnheard bool       `json:"messageUnheard,omitempty"`
	LastActivityAt *time.Time `json:"lastActivityAt"`
	CreatedAt      time.Time  `json:"createdAt"`
	ObsoleteAt     *time.Time `json:"obsoleteAt"`
	RemovedAt      *time.Time `json:"removedAt"`
	StartRefusal   *string    `json:"startRefusal"`
	StartRefusedAt *time.Time `json:"startRefusedAt"`
	Waits          []WaitView `json:"waits"`
	Attention      *Attention `json:"attention"`
	BlockedAt      *time.Time `json:"blockedAt"`
	DeskAskedAt    *time.Time `json:"deskAskedAt"`
	Phase          *string    `json:"phase"`
	PhaseSince     *time.Time `json:"phaseSince"`
	PhaseDetail    *string    `json:"phaseDetail"`
	Slot           string     `json:"slot"`
	Kind           string     `json:"kind,omitempty"`
	Name           *string    `json:"name,omitempty"`
	ProjectID      *string    `json:"projectId,omitempty"`
	ProjectSlug    *string    `json:"projectSlug,omitempty"`
	Surface        *string    `json:"surface,omitempty"`
	// Adhoc is true for an agent a person leads on their own machine (qits-4755):
	// Leader is that person's qits-idp subject, Host their machine.
	Adhoc  bool    `json:"adhoc,omitempty"`
	Leader *string `json:"leader,omitempty"`
	Host   *string `json:"host,omitempty"`
}

// Branch is a branch the agent pushed.
type Branch struct {
	RepositoryID   string     `json:"repositoryId"`
	RepositoryName *string    `json:"repositoryName,omitempty"`
	Branch         string     `json:"branch"`
	SHA            *string    `json:"sha"`
	PushedAt       *time.Time `json:"pushedAt"`
}

// Attention is what an agent needs a person for.
type Attention struct {
	Code   string     `json:"code"`
	Reason *string    `json:"reason"`
	Since  *time.Time `json:"since"`
	WaitID *string    `json:"waitId"`
}

// WaitView is the Java WaitView: an open wait of the agent.
type WaitView struct {
	ID                 string          `json:"id"`
	AgentID            *string         `json:"agentId"`
	Label              string          `json:"label"`
	Selection          json.RawMessage `json:"selection"`
	State              string          `json:"state"`
	CreatedAt          time.Time       `json:"createdAt"`
	ExpiresAt          *time.Time      `json:"expiresAt"`
	MatchedEventID     *string         `json:"matchedEventId"`
	ClosedAt           *time.Time      `json:"closedAt"`
	SubjectKind        *string         `json:"subjectKind"`
	SubjectRef         *string         `json:"subjectRef"`
	SubjectID          *string         `json:"subjectId"`
	SubjectQualifiedID *string         `json:"subjectQualifiedId"`
	TargetStates       []string        `json:"targetStates"`
	SubjectState       *string         `json:"subjectState"`
	SubjectStateAt     *time.Time      `json:"subjectStateAt"`
	SubjectExpectedBy  *time.Time      `json:"subjectExpectedBy"`
	SubjectError       *string         `json:"subjectError"`
	BrokenReason       *string         `json:"brokenReason"`
}

// waitView is WaitView.of(AgentWaits.view(w)): an unreadable selection is
// its text.
func waitView(w store.AgentWait) WaitView {
	v := WaitView{ID: w.ID.String(), Label: w.Label, State: w.State, CreatedAt: w.CreatedAt,
		ExpiresAt: w.ExpiresAt, MatchedEventID: w.MatchedEventID, ClosedAt: w.ClosedAt,
		SubjectKind: w.SubjectKind, SubjectRef: w.SubjectRef, SubjectID: w.SubjectID,
		SubjectQualifiedID: w.SubjectQualifiedID, TargetStates: targetStatesOf(w.TargetStates),
		SubjectState: w.SubjectState, SubjectStateAt: w.SubjectStateAt, SubjectExpectedBy: w.SubjectExpectedBy,
		SubjectError: w.SubjectError, BrokenReason: w.BrokenReason, Selection: json.RawMessage("null")}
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

// The phases and slot words (Java AgentPhase, AgentSlot).
const (
	PhaseQueued       = "QUEUED"
	PhaseProvisioning = "PROVISIONING"
	PhaseStarting     = "STARTING"
	PhaseReady        = "READY"
	SlotHeld          = "HELD"
	SlotQueued        = "QUEUED"
	SlotNone          = "NONE"
)

type phaseReading struct {
	phase  *string
	since  *time.Time
	detail *string
}

// phaseOf is Java AgentPhases.of: how far an agent's start has come.
func phaseOf(a store.AgentWorktree, slot *store.Workspace, daemonConnected, startedHere bool, activity *string) phaseReading {
	if a.State == store.AgentRemoved || (a.RunState != store.RunQueued && a.RunState != store.RunRunning) {
		return phaseReading{}
	}
	if a.RunState == store.RunQueued {
		queued := a.CreatedAt
		if a.QueuedAt != nil {
			queued = *a.QueuedAt
		}
		return phaseReading{phase: ptr(PhaseQueued), since: &queued}
	}
	if slot != nil && slot.RuntimeStatus == store.RuntimeQueued {
		since := a.PlacedAt
		if slot.QueuedAt != nil {
			since = slot.QueuedAt
		}
		return phaseReading{phase: ptr(PhaseQueued), since: since, detail: slotDetail(slot)}
	}
	if slot != nil && slot.RuntimeStatus == store.RuntimeStopped && slot.LeaseID == nil && !daemonConnected &&
		a.PendingText == nil && !alwaysPlaced(a) {
		// Its workspace stopped under it and nothing starts it until a turn arrives (qits-4237).
		return phaseReading{}
	}
	if slot == nil || slot.RuntimeStatus != store.RuntimeRunning || !daemonConnected {
		r := phaseReading{phase: ptr(PhaseProvisioning), since: a.PlacedAt}
		if slot != nil {
			r.detail = slotDetail(slot)
		}
		return r
	}
	if a.StartedAt != nil {
		return phaseReading{phase: ptr(PhaseReady), since: a.StartedAt}
	}
	if a.PlacedAt == nil && (startedHere || activity != nil) {
		return phaseReading{phase: ptr(PhaseReady)}
	}
	return phaseReading{phase: ptr(PhaseStarting), since: a.PlacedAt}
}

func slotDetail(w *store.Workspace) *string {
	if w.RuntimeError == nil || strings.TrimSpace(*w.RuntimeError) == "" {
		return nil
	}
	return w.RuntimeError
}

// slotOf is Java AgentSlots.of for a TARGET slot.
func slotOf(a store.AgentWorktree, w *store.Workspace) string {
	if a.State == store.AgentRemoved {
		return SlotNone
	}
	if a.WorkspaceID == nil {
		if a.RunState == store.RunQueued {
			return SlotQueued
		}
		return SlotNone
	}
	switch {
	case w == nil, w.RuntimeStatus == store.RuntimeFailed:
		return SlotNone
	case w.RuntimeStatus == store.RuntimeQueued:
		return SlotQueued
	case w.LeaseID != nil && (w.TargetID != nil || w.Adhoc):
		return SlotHeld
	}
	return SlotNone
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
	names := map[string]*string{}
	repoName := func(id string) *string {
		name, known := names[id]
		if !known {
			if v := s.twins.repository(ctx, id); v != "" {
				name = &v
			}
			names[id] = name
		}
		return name
	}
	pushed := map[uuid.UUID][]Branch{}
	branches, err := s.q.ListAgentBranchesOfAgents(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, b := range branches {
		pushed[b.AgentID] = append(pushed[b.AgentID], Branch{RepositoryID: b.RepositoryID, RepositoryName: repoName(b.RepositoryID), Branch: b.Branch, SHA: b.Sha, PushedAt: ptr(b.PushedAt)})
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
	connected := map[int64]bool{}
	for id := range slots {
		connected[id] = s.daemonLive(id)
	}
	for _, a := range rows {
		var reported *string
		if a.State != store.AgentRemoved {
			if st, ok := s.activity.reportedOf(a); ok {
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
		v := Agent{
			AgentID: a.ID.String(), WorkspaceRowID: a.WorkspaceID, RepositoryID: a.RepositoryID, RepositoryName: repoName(a.RepositoryID), WorkID: deref(a.WorkID),
			EntityID: a.EntityID, TicketID: a.TicketID, EpicID: a.EpicID, WrapperBranch: deref(a.WrapperBranch),
			Branches: pushed[a.ID], State: a.State, RunState: a.RunState, Admin: a.AdminAgent, Harness: a.Harness, SessionID: a.SessionID,
			EntityTitle: a.EntityTitle, EntityStatus: a.EntityStatus, EntityBlocked: a.EntityBlocked,
			Activity: reported, WaitingSince: a.WaitingSince, LastActivityAt: a.LastActivityAt,
			MessageUnheard: a.PendingText != nil,
			CreatedAt:      a.CreatedAt, ObsoleteAt: a.ObsoleteAt, RemovedAt: a.RemovedAt,
			StartRefusal: a.StartRefusal, StartRefusedAt: a.StartRefusedAt, Waits: waits[a.ID],
			BlockedAt: a.BlockedAt, DeskAskedAt: a.DeskAskedAt,
			Phase: ph.phase, PhaseSince: ph.since, PhaseDetail: ph.detail, Slot: slotOf(a, slot),
		}
		if isAdhoc(a) {
			v.Adhoc = true
			if slot != nil {
				v.Leader, v.Host = slot.Leader, slot.Host
			}
		}
		if holdsNoItem(a) {
			v.Kind = a.Kind
			v.Name = a.AgentName
			v.ProjectID = a.ProjectID
			v.ProjectSlug = a.ProjectSlug
			v.Surface = a.Surface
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
		if label := s.UnheardLabel(a); label != "" {
			since := a.WaitingSince
			if a.SaidFirstAt != nil {
				since = a.SaidFirstAt
			}
			if v.WaitingOnSince == nil || since.Before(*v.WaitingOnSince) {
				v.WaitingOnSince = since
			}
			v.WaitingOn = ptr(joinLabels(deref(v.WaitingOn), label))
		}
		if a.AttentionCode != nil && a.State == store.AgentActive {
			v.Attention = &Attention{Code: *a.AttentionCode, Reason: a.AttentionReason, Since: a.AttentionSince}
			if a.AttentionWaitID != nil {
				v.Attention.WaitID = ptr(a.AttentionWaitID.String())
			}
		}
		out = append(out, v)
	}
	return out, nil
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

// List are the agents, newest first, each filter optional; projectID keeps
// those whose repository is in that project.
func (s *Service) List(ctx context.Context, workID *string, workspaceID *int64, state *string, projectID string) ([]Agent, error) {
	rows, err := s.q.SearchAgents(ctx, store.SearchAgentsParams{WorkID: workID, WorkspaceID: workspaceID, State: state})
	if err != nil {
		return nil, err
	}
	if wanted := strings.TrimSpace(projectID); wanted != "" {
		in := map[string]bool{}
		kept := rows[:0]
		for _, a := range rows {
			ok, seen := in[a.RepositoryID]
			if !seen {
				ok = s.projectOf(ctx, a.RepositoryID) == wanted
				in[a.RepositoryID] = ok
			}
			if ok {
				kept = append(kept, a)
			}
		}
		rows = kept
	}
	return s.views(ctx, rows)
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

// Referencing are every agent of these work items, newest first.
func (s *Service) Referencing(ctx context.Context, workIDs []string) ([]Agent, error) {
	if len(workIDs) == 0 {
		return []Agent{}, nil
	}
	rows, err := s.q.ListAgentsByWorks(ctx, workIDs)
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
	rows, err := s.q.ListAgentsByWorks(ctx, []string{workID})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, a := range rows {
		if seen[a.RepositoryID] {
			continue
		}
		seen[a.RepositoryID] = true
		out = append(out, s.projectOf(ctx, a.RepositoryID))
	}
	return out, nil
}

// ProjectOfWorkItem is the work item's project as qits-projects answers it:
// found = false for an item it does not know.
func (s *Service) ProjectOfWorkItem(ctx context.Context, workID string) (string, bool, error) {
	if s.Projects == nil {
		return "", false, errors.New("qits-projects is not configured")
	}
	w, found, err := s.Projects.WorkItem(ctx, workID)
	return w.ProjectID, found, err
}

// ProjectOfAgent is the project of an agent's repository: found = false for
// an unknown agent, "" when the project cannot be named.
func (s *Service) ProjectOfAgent(ctx context.Context, id uuid.UUID) (string, bool, error) {
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found {
		return "", found, err
	}
	return s.projectOf(ctx, a.RepositoryID), true, nil
}

// ProjectOfRepository is a repository's project: found = false for an
// unknown repository; an error when qits-projects did not answer.
func (s *Service) ProjectOfRepository(ctx context.Context, repositoryID string) (string, bool, error) {
	r, found, err := s.Repositories.Find(ctx, repositoryID)
	return r.ProjectID, found, err
}

// projectOf is a repository's project, "" when it cannot be named.
func (s *Service) projectOf(ctx context.Context, repositoryID string) string {
	if repositoryID == "" || s.Repositories == nil {
		return ""
	}
	r, found, err := s.Repositories.Find(ctx, repositoryID)
	if err != nil || !found {
		return ""
	}
	return r.ProjectID
}
