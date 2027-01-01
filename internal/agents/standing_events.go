package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// StandingAgentsID is the durable listener consumer id for standing agent
// operational events (qits-4213).
const StandingAgentsID = "qits-workspaces-goservice.StandingAgents"

// Event names handled by the standing agent listener.
const (
	NameEntityAssigned     = "EntityAssigned"
	NameEntityTransitioned = "EntityTransitioned"
	NameEntityBlockChanged = "EntityBlockChanged"
)

// EntityAssignedEvent is the subset of qits-projects' EntityAssigned read for standing agents.
type EntityAssignedEvent struct {
	EntityID         string  `json:"entityId"`
	ProjectID        string  `json:"projectId"`
	Number           int64   `json:"number"`
	QualifiedID      string  `json:"qualifiedId"`
	Archetype        string  `json:"archetype"`
	Title            string  `json:"title"`
	Status           string  `json:"status"`
	PreviousAssignee *string `json:"previousAssignee"`
	Assignee         *string `json:"assignee"`
	// USER or AGENT and the holder's id. Null for nobody, for a name from before
	// the ids, and from a qits-projects that has none (qits-5034).
	PreviousAssigneeType *string    `json:"previousAssigneeType"`
	PreviousAssigneeID   *string    `json:"previousAssigneeId"`
	AssigneeType         *string    `json:"assigneeType"`
	AssigneeID           *string    `json:"assigneeId"`
	ChangedBy            *string    `json:"changedBy"`
	ChangedByName        *string    `json:"changedByName"`
	AssignedAt           *time.Time `json:"assignedAt"`
	NeededBy             []string   `json:"neededBy"`
	NeededByQualifiedIDs []string   `json:"neededByQualifiedIds"`
	ProjectSlug          string     `json:"projectSlug"`
}

// EntityTransitionedEvent is the subset of qits-projects' EntityTransitioned read for standing agents.
type EntityTransitionedEvent struct {
	TransitionedAt *time.Time                 `json:"transitionedAt"`
	Entities       []EntityTransitionedEntity `json:"entities"`
}

// EntityTransitionedEntity is one entry in EntityTransitioned.entities.
type EntityTransitionedEntity struct {
	EntityID      string   `json:"entityId"`
	Number        int64    `json:"number"`
	QualifiedID   string   `json:"qualifiedId"`
	Status        string   `json:"status"`
	StatusBefore  *string  `json:"statusBefore"`
	ChangedBy     *string  `json:"changedBy"`
	ChangedByName *string  `json:"changedByName"`
	NeededBy      []string `json:"neededBy"`

	NeededByQualifiedIDs []string `json:"neededByQualifiedIds"`
}

// EntityCommentedEvent is the subset of qits-projects' EntityCommented read for standing agents.
type EntityCommentedEvent struct {
	EntityID      string   `json:"entityId"`
	RootEntityID  *string  `json:"rootEntityId"`
	ProjectID     string   `json:"projectId"`
	Number        int64    `json:"number"`
	QualifiedID   string   `json:"qualifiedId"`
	Author        string   `json:"author"`
	AuthorName    *string  `json:"authorName"`
	AuthorAgentOf *string  `json:"authorAgentOf"`
	ChangedBy     *string  `json:"changedBy"`
	Mentions      []string `json:"mentions"`
	NeededBy      []string `json:"neededBy"`

	NeededByQualifiedIDs []string `json:"neededByQualifiedIds"`
	RootQualifiedID      string   `json:"rootQualifiedId"`
	ProjectSlug          string   `json:"projectSlug"`
}

// EntityBlockChangedEvent is the subset of qits-projects' EntityBlockChanged read for standing agents.
type EntityBlockChangedEvent struct {
	EntityID      string   `json:"entityId"`
	ProjectID     string   `json:"projectId"`
	Number        int64    `json:"number"`
	QualifiedID   string   `json:"qualifiedId"`
	Blocked       bool     `json:"blocked"`
	Reason        *string  `json:"reason"`
	CreatedBy     *string  `json:"createdBy"`
	ChangedBy     *string  `json:"changedBy"`
	ChangedByName *string  `json:"changedByName"`
	NeededBy      []string `json:"neededBy"`

	NeededByQualifiedIDs []string `json:"neededByQualifiedIds"`
	ProjectSlug          string   `json:"projectSlug"`
}

// The events name their items and project by the UUIDs, by the readable ids beside them, or by the
// readable ids alone (qits-4935): eventRef and projectRefOf read them.

func (s *Service) standingListener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: StandingAgentsID,
		Names:      []string{NameEntityAssigned, NameEntityTransitioned, NameEntityCommented, NameEntityBlockChanged},
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			switch f.Name {
			case NameEntityAssigned:
				var e EntityAssignedEvent
				if err := f.Decode(&e); err != nil {
					s.log().Debug("EntityAssigned did not bind; ignored", "event", f.ID, "error", err)
					return nil
				}
				// An unassignment comes without its assignee, because the stream leaves out what is null,
				// but with claimed false (qits-5073). An event with neither says nothing, and releases no
				// claim: the reconcile reads the item itself (qits-4382).
				var said struct {
					Assignee json.RawMessage `json:"assignee"`
					Claimed  *bool           `json:"claimed"`
				}
				if err := f.Decode(&said); err != nil || (said.Assignee == nil && (said.Claimed == nil || *said.Claimed)) {
					s.log().Warn("an EntityAssigned names no assignee; ignored, the reconcile settles the claims", "event", f.ID, "entity", e.EntityID)
					return nil
				}
				return s.OnStandingEntityAssigned(ctx, f.ID, e, f.OccurredAt)
			case NameEntityTransitioned:
				var e EntityTransitionedEvent
				if err := f.Decode(&e); err != nil {
					s.log().Debug("EntityTransitioned did not bind; ignored", "event", f.ID, "error", err)
					return nil
				}
				return s.OnStandingEntityTransitioned(ctx, f.ID, e, f.OccurredAt)
			case NameEntityCommented:
				var e EntityCommentedEvent
				if err := f.Decode(&e); err != nil {
					s.log().Debug("EntityCommented did not bind; ignored", "event", f.ID, "error", err)
					return nil
				}
				return s.OnStandingEntityCommented(ctx, f.ID, e)
			case NameEntityBlockChanged:
				var e EntityBlockChangedEvent
				if err := f.Decode(&e); err != nil {
					s.log().Debug("EntityBlockChanged did not bind; ignored", "event", f.ID, "error", err)
					return nil
				}
				return s.OnStandingEntityBlockChanged(ctx, f.ID, e)
			}
			return nil
		},
	}
}

// assignee is who qits-projects says holds a work item.
type assignee struct {
	name, typ, id *string
}

func (e EntityAssignedEvent) holder() assignee {
	return assignee{e.Assignee, e.AssigneeType, e.AssigneeID}
}

func (e EntityAssignedEvent) previousHolder() assignee {
	return assignee{e.PreviousAssignee, e.PreviousAssigneeType, e.PreviousAssigneeID}
}

// nameAlone: the holder has no type and no id, so only the name tells who it is.
func (h assignee) nameAlone() bool {
	return strings.TrimSpace(deref(h.typ)) == "" && strings.TrimSpace(deref(h.id)) == ""
}

// isAgent: the holder's type and id are those of the agent with this id.
func (h assignee) isAgent(id uuid.UUID) bool {
	return strings.TrimSpace(deref(h.typ)) == assigneeAgent && strings.EqualFold(strings.TrimSpace(deref(h.id)), id.String())
}

// standingMatchesAssignee: a holds the item. The holder's type and id decide;
// the name or the token subject only where there are none (qits-5034).
func standingMatchesAssignee(a store.AgentWorktree, h assignee) bool {
	if !h.nameAlone() {
		return h.isAgent(a.ID)
	}
	v := strings.TrimSpace(deref(h.name))
	if v == "" {
		return false
	}
	if a.AgentName != nil && strings.EqualFold(strings.TrimSpace(*a.AgentName), v) {
		return true
	}
	if a.CommissionedTokenSubject != nil && *a.CommissionedTokenSubject == v {
		return true
	}
	return false
}

// standingItemID is the readable id of an event's item: the one the event says, the one it was looked up
// by, or the slug of the item's own project with its number. "" when none of them is known: an agent's
// project says nothing of the item's.
func standingItemID(qualifiedID string, item workids.Ref, project projectRef, number int64) string {
	switch {
	case strings.TrimSpace(qualifiedID) != "":
		return strings.TrimSpace(qualifiedID)
	case item.QualifiedID != "":
		return item.QualifiedID
	case project.slug != "" && number > 0:
		return fmt.Sprintf("%s-%d", project.slug, number)
	}
	return ""
}

// eventItemName is standingItemID for a text, which names an item without a readable id by its UUID.
func eventItemName(qualifiedID string, item workids.Ref, project projectRef, number int64) string {
	return cmp.Or(standingItemID(qualifiedID, item, project, number), item.WorkID, "a work item")
}

// standingActor is who did it, for an agent to read: the name, else the
// principal. "" for nobody and for an id, which says nothing to a reader.
func standingActor(name, fallback *string) string {
	for _, s := range []*string{name, fallback} {
		if who := strings.TrimSpace(deref(s)); who != "" && !idWithin.MatchString(who) {
			return who
		}
	}
	return ""
}

// idWithin is a user's id, or the token of an agent with its id in it.
var idWithin = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

func commentWho(e EntityCommentedEvent) string {
	if e.AuthorAgentOf != nil && strings.TrimSpace(*e.AuthorAgentOf) != "" {
		return cmp.Or(standingActor(nil, e.AuthorAgentOf), "Somebody") + "'s agent"
	}
	return cmp.Or(standingActor(e.AuthorName, &e.Author), "Somebody")
}

func joinedList(ids []string) string {
	if len(ids) == 1 {
		return ids[0]
	}
	return strings.Join(ids[:len(ids)-1], ", ") + " and " + ids[len(ids)-1]
}

func whichNeeds(held []string) string {
	verb := " needs"
	if len(held) != 1 {
		verb = " need"
	}
	return "which " + joinedList(held) + verb
}

func clearedByTransition(e EntityBlockChangedEvent) bool {
	return !e.Blocked && e.Reason != nil && strings.HasPrefix(*e.Reason, "cleared by transition to ")
}

func microsTime(t *time.Time, fallback time.Time) time.Time {
	if t != nil && !t.IsZero() {
		return t.Truncate(time.Microsecond)
	}
	if !fallback.IsZero() {
		return fallback.Truncate(time.Microsecond)
	}
	return time.Now().Truncate(time.Microsecond)
}

// queueStandingTurn appends text to the pending_text of an agent that holds claims inside its
// own transaction, claiming sourceEventID in standing_agent_notice so
// redeliveries never duplicate turns. Never wakes a STOPPED agent.
func (s *Service) queueStandingTurn(ctx context.Context, agentID uuid.UUID, sourceEventID, text string) (bool, error) {
	return s.queueNotice(ctx, agentID, sourceEventID, text, holdsClaims)
}

// queueNotice is queueStandingTurn for the agents that may takes.
func (s *Service) queueNotice(ctx context.Context, agentID uuid.UUID, sourceEventID, text string, may func(store.AgentWorktree) bool) (bool, error) {
	text = notify.WrapNotification(text)
	if text == "" {
		return false, nil
	}
	var row store.AgentWorktree
	queued := false
	err := s.tx(ctx, func(q *store.Queries) error {
		a, found, err := lockAgent(ctx, q, agentID)
		if err != nil || !found || a.State != apigen.AgentStateActive.String() || !may(a) {
			return err
		}
		if s.beingRemoved(a) { // the event comes again, and finds it removed or not
			return errBeingRemoved
		}
		if sourceEventID != "" {
			n, err := q.ClaimStandingNotice(ctx, store.ClaimStandingNoticeParams{
				AgentID:       agentID,
				SourceEventID: sourceEventID,
				NoticedAt:     s.now(),
			})
			if err != nil || n == 0 {
				return err
			}
		}
		s.appendTurn(&a, text, false)
		row = a
		queued = true
		return update(ctx, q, a)
	})
	if err != nil || !queued {
		return false, err
	}
	if row.RunState != apigen.AgentRunStateStopped.String() {
		s.bringUp(ctx, row)
		s.Kick()
	}
	return true, nil
}

// openClaimsOn are the open claims on the item, of every agent.
func (s *Service) openClaimsOn(ctx context.Context, item workids.Ref) ([]store.StandingAgentClaim, error) {
	return s.q.ListOpenStandingClaimsByEntity(ctx, store.ListOpenStandingClaimsByEntityParams{QualifiedID: item.QualifiedID, EntityID: item.WorkID})
}

// heldNeeding returns the active named agents holding an open claim on any root
// in neededBy (excluding item itself and any agent holding item directly).
func (s *Service) heldNeeding(ctx context.Context, item workids.Ref, neededBy, neededByQualified []string) (map[uuid.UUID][]string, []uuid.UUID, error) {
	held := map[uuid.UUID][]string{}
	var order []uuid.UUID
	if item.IsZero() {
		return held, order, nil
	}
	roots, err := s.eventRefs(ctx, neededBy, neededByQualified)
	if err != nil {
		return nil, nil, err
	}
	for _, root := range roots {
		if root.IsZero() || root.Is(item) {
			continue
		}
		claims, err := s.openClaimsOn(ctx, root)
		if err != nil {
			return nil, nil, err
		}
		for _, c := range claims {
			ids, ok := held[c.AgentID]
			if !ok {
				order = append(order, c.AgentID)
			}
			exists := false
			for _, x := range ids {
				if x == c.QualifiedID {
					exists = true
					break
				}
			}
			if !exists {
				held[c.AgentID] = append(ids, c.QualifiedID)
			}
		}
	}
	if len(held) == 0 {
		return held, order, nil
	}
	direct, err := s.openClaimsOn(ctx, item)
	if err != nil {
		return nil, nil, err
	}
	for _, d := range direct {
		delete(held, d.AgentID)
	}
	filtered := order[:0]
	for _, id := range order {
		if _, ok := held[id]; ok {
			filtered = append(filtered, id)
		}
	}
	return held, filtered, nil
}

// OnStandingEntityAssigned updates standing agent claims, queues ASSIGNED and
// NEED turns, tells the previous holder (taken_over.go), and syncs IDP git-refs
// outside DB transactions.
func (s *Service) OnStandingEntityAssigned(ctx context.Context, eventID string, e EntityAssignedEvent, occurredAt time.Time) error {
	project := projectRefOf(e.ProjectID, e.ProjectSlug)
	item, err := s.eventRef(ctx, e.EntityID, e.QualifiedID)
	if err != nil || item.IsZero() || project.isZero() {
		return err
	}
	at := microsTime(e.AssignedAt, occurredAt)
	roster, err := s.namedAgents(ctx, project)
	if err != nil {
		return err
	}
	of := membersOf(roster)
	if roster, err = s.withHolders(ctx, roster, e.previousHolder(), e.holder()); err != nil {
		return err
	}
	// A failure is returned only after the Git refs of the moved agents are
	// synced: the next delivery finds their claims settled and syncs nothing.
	var failed []error
	var moved, gained []uuid.UUID
	var losers []store.AgentWorktree
	for _, agent := range roster {
		if isOwnItem(agent, item) {
			continue // the dispatch gave it the item, and dispatchedHolder tells it of the loss
		}
		was := of.holds(agent, e.previousHolder())
		is := of.holds(agent, e.holder())
		changed := false
		if namedForWork(agent) && (was || is) {
			s.sessionNameDue(agent.ID)
			defer s.Kick()
		}
		if was && !is {
			losers = append(losers, agent)
			changed, err = s.releaseStandingClaimForMove(ctx, agent, item, at, e.ChangedBy)
			if err != nil {
				failed = append(failed, err)
			}
			if isWorker(agent) && s.endWorkerMemoryForItem(ctx, agent.ID, item, "item unassigned") {
				changed = true
			}
		}
		if is && !was {
			if err := s.assignedDuringRemoval(ctx, agent, eventItemName(e.QualifiedID, item, project, e.Number), at); err != nil {
				failed = append(failed, err)
				continue
			}
		}
		if is {
			opened, notifyText, err := s.openStandingClaimForMove(ctx, agent, item, project, at, e)
			if err != nil {
				failed = append(failed, err)
			}
			changed = opened
			if opened {
				gained = append(gained, agent.ID)
			}
			if notifyText != "" {
				if _, err := s.queueStandingTurn(ctx, agent.ID, eventID, notifyText); err != nil {
					failed = append(failed, err)
				}
			}
		}
		if changed {
			moved = append(moved, agent.ID)
		}
	}
	// Sync dynamic git-refs outside transactions.
	for _, agentID := range moved {
		s.syncStandingAgentByID(ctx, agentID)
		s.reconcileWorkerMemoryForAgent(ctx, agentID)
	}
	for _, agentID := range gained {
		s.bringWorktrees(ctx, agentID, nil)
	}

	agent, found, err := s.dispatchedHolder(ctx, item, e)
	if err != nil {
		failed = append(failed, err)
	} else if found && !slices.ContainsFunc(losers, func(a store.AgentWorktree) bool { return a.ID == agent.ID }) {
		losers = append(losers, agent)
	}
	for _, agent := range losers {
		if err := s.tellTakenOver(ctx, eventID, agent, item, e); err != nil {
			failed = append(failed, err)
		}
	}
	if len(failed) > 0 {
		return errors.Join(failed...)
	}

	// NEED turns for holders of roots needing this item.
	held, order, err := s.heldNeeding(ctx, item, e.NeededBy, e.NeededByQualifiedIDs)
	if err != nil {
		return err
	}
	who := standingActor(e.ChangedByName, e.ChangedBy)
	for _, agentID := range order {
		agent, found, err := s.getAgent(ctx, agentID)
		if err != nil || !found || !hearsOf(agent, item) {
			continue
		}
		if e.ChangedBy != nil && agent.CommissionedTokenSubject != nil && *e.ChangedBy == *agent.CommissionedTokenSubject {
			continue
		}
		if of.holds(agent, e.holder()) || of.holds(agent, e.previousHolder()) {
			continue
		}
		what := "was unassigned"
		if e.Assignee != nil && strings.TrimSpace(*e.Assignee) != "" {
			what = "was assigned to " + strings.TrimSpace(*e.Assignee)
		}
		line := "(" + eventItemName(e.QualifiedID, item, project, e.Number) + ", " + whichNeeds(held[agentID]) + ", " + what
		if who != "" {
			line += " by " + who
		}
		line += ")"
		if _, err := s.queueStandingTurn(ctx, agentID, eventID, line); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) releaseStandingClaimForMove(ctx context.Context, agent store.AgentWorktree, item workids.Ref, at time.Time, by *string) (bool, error) {
	open, err := s.q.FindOpenStandingClaimByAgentAndEntity(ctx, store.FindOpenStandingClaimByAgentAndEntityParams{
		AgentID: agent.ID, QualifiedID: item.QualifiedID, EntityID: item.WorkID,
	})
	if isNoRows(err) {
		// Forget closure so a later reopen does not hand back an item reassigned away while closed.
		last, err := s.q.FindLatestStandingClaimByAgentAndEntity(ctx, store.FindLatestStandingClaimByAgentAndEntityParams{
			AgentID: agent.ID, QualifiedID: item.QualifiedID, EntityID: item.WorkID,
		})
		if err == nil && last.ReleasedOn != nil && last.ReleasedAt != nil && last.ReleasedAt.Before(at) {
			_, _ = s.q.ClearStandingClaimReleasedOn(ctx, last.ID)
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	releasedBy := "unknown"
	if by != nil && strings.TrimSpace(*by) != "" {
		releasedBy = strings.TrimSpace(*by)
	}
	if _, err := s.q.ReleaseStandingClaim(ctx, store.ReleaseStandingClaimParams{
		ID:         open.ID,
		ReleasedAt: &at,
		ReleasedBy: &releasedBy,
		ReleasedOn: nil,
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) openStandingClaimForMove(ctx context.Context, agent store.AgentWorktree, item workids.Ref, project projectRef, at time.Time, e EntityAssignedEvent) (bool, string, error) {
	count, err := s.q.CountExistingStandingClaim(ctx, store.CountExistingStandingClaimParams{
		AgentID: agent.ID, QualifiedID: item.QualifiedID, EntityID: item.WorkID, ClaimedAt: at,
	})
	if err != nil {
		return false, "", err
	}
	if count > 0 {
		return false, "", nil
	}
	// The claim is stored with the item's UUID too, where qits-projects says it.
	stored, found, err := s.workIDs.Find(ctx, cmp.Or(item.WorkID, item.QualifiedID))
	if err != nil {
		return false, "", err
	}
	if !found {
		s.log().Warn("an event assigns a work item qits-projects does not know; no claim is made", "agent", agent.ID, "item", item)
		return false, "", nil
	}
	qid := standingItemID(e.QualifiedID, workids.Ref{QualifiedID: cmp.Or(item.QualifiedID, stored.QualifiedID)}, project, e.Number)
	if qid == "" {
		s.log().Warn("an event assigns a work item without its readable id; the reconcile makes the claim", "agent", agent.ID, "item", item)
		return false, "", nil
	}
	arch := strings.TrimSpace(e.Archetype)
	if arch == "" {
		arch = "UNKNOWN"
	}
	by := "unknown"
	if e.ChangedBy != nil && strings.TrimSpace(*e.ChangedBy) != "" {
		by = strings.TrimSpace(*e.ChangedBy)
	}
	_, err = s.q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{
		ID:           uuid.Must(uuid.NewV7()),
		AgentID:      agent.ID,
		EntityID:     trimmed(&stored.WorkID),
		QualifiedID:  qid,
		Archetype:    arch,
		Title:        e.Title,
		ClaimedBy:    &by,
		ClaimedAt:    at,
		EntityStatus: upperStatus(e.Status),
	})
	if err != nil {
		if uniqueViolation(err) {
			return false, "", nil
		}
		return false, "", err
	}
	// Self-assignment opens the claim silently.
	if e.ChangedBy != nil && agent.CommissionedTokenSubject != nil && *e.ChangedBy == *agent.CommissionedTokenSubject {
		return true, "", nil
	}
	return true, assignedText(standingActor(e.ChangedByName, e.ChangedBy), qid), nil
}

// assignedText is `(<who> has assigned <item> to you)`; who is "" when that is not known.
func assignedText(who, item string) string {
	return "(" + cmp.Or(who, "Somebody") + " has assigned " + item + " to you)"
}

// OnStandingEntityTransitioned closes/reopens claims on DONE|DROPPED|RESOLVED|OBSOLETE,
// delivers NEED turns to holders of needing roots, and syncs IDP git-refs outside tx.
func (s *Service) OnStandingEntityTransitioned(ctx context.Context, eventID string, e EntityTransitionedEvent, occurredAt time.Time) error {
	if len(e.Entities) == 0 {
		return nil
	}
	at := microsTime(e.TransitionedAt, occurredAt)
	movedSet := map[uuid.UUID]bool{}
	memorySet := map[uuid.UUID]bool{}
	var moved, gained, memoryMoved []uuid.UUID
	addMoved := func(id uuid.UUID) {
		if !movedSet[id] {
			movedSet[id] = true
			moved = append(moved, id)
		}
		if !memorySet[id] {
			memorySet[id] = true
			memoryMoved = append(memoryMoved, id)
		}
	}
	addMemoryMoved := func(id uuid.UUID) {
		if !memorySet[id] {
			memorySet[id] = true
			memoryMoved = append(memoryMoved, id)
		}
	}
	needLines := map[uuid.UUID][]string{}
	var needOrder []uuid.UUID

	for _, ent := range e.Entities {
		if strings.TrimSpace(ent.Status) == "" {
			continue
		}
		if ent.StatusBefore != nil && *ent.StatusBefore == ent.Status {
			continue
		}
		item, err := s.eventRef(ctx, ent.EntityID, ent.QualifiedID)
		if err != nil {
			return err
		}
		if item.IsZero() {
			continue
		}
		s.namesAfterTransition(ctx, item)
		by := "unknown"
		if ent.ChangedBy != nil && strings.TrimSpace(*ent.ChangedBy) != "" {
			by = strings.TrimSpace(*ent.ChangedBy)
		}
		if isClosedClaimStatus(ent.Status) {
			open, err := s.openClaimsOn(ctx, item)
			if err != nil {
				return err
			}
			for _, c := range open {
				if c.ClaimedAt.Before(at) {
					status := strings.ToUpper(strings.TrimSpace(ent.Status))
					if _, err := s.q.ReleaseStandingClaim(ctx, store.ReleaseStandingClaimParams{
						ID:         c.ID,
						ReleasedAt: &at,
						ReleasedBy: &by,
						ReleasedOn: &status,
					}); err != nil {
						return err
					}
					s.endWorkerMemoryForItem(ctx, c.AgentID, item, "item "+status)
					addMoved(c.AgentID)
				}
			}
		} else {
			if ent.StatusBefore != nil && isClosedClaimStatus(*ent.StatusBefore) {
				count, err := s.q.CountOpenStandingClaimsByEntity(ctx,
					store.CountOpenStandingClaimsByEntityParams{QualifiedID: item.QualifiedID, EntityID: item.WorkID})
				if err != nil {
					return err
				}
				if count == 0 {
					last, err := s.q.FindLatestStandingClaimByEntity(ctx,
						store.FindLatestStandingClaimByEntityParams{QualifiedID: item.QualifiedID, EntityID: item.WorkID})
					if err == nil && last.ReleasedOn != nil && last.ReleasedAt != nil && last.ReleasedAt.Before(at) {
						agent, found, err := s.getAgent(ctx, last.AgentID)
						if err == nil && found && hearsOf(agent, item) {
							_, err = s.q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{
								ID:           uuid.Must(uuid.NewV7()),
								AgentID:      last.AgentID,
								EntityID:     last.EntityID,
								QualifiedID:  last.QualifiedID,
								Archetype:    last.Archetype,
								Title:        last.Title,
								ClaimedBy:    &by,
								ClaimedAt:    at,
								EntityStatus: upperStatus(ent.Status),
							})
							if err == nil {
								addMoved(last.AgentID)
								gained = append(gained, last.AgentID)
							}
						}
					}
				}
			}
			// Keep entity_status current on open claims (e.g. IMPLEMENTING -> VERIFIED or VERIFIED -> IMPLEMENTING).
			if st := upperStatus(ent.Status); st != nil {
				open, err := s.openClaimsOn(ctx, item)
				if err != nil {
					return err
				}
				for _, c := range open {
					if deref(c.EntityStatus) != *st {
						if _, err := s.q.UpdateStandingClaimStatus(ctx, store.UpdateStandingClaimStatusParams{
							ID:           c.ID,
							EntityStatus: st,
						}); err != nil {
							return err
						}
						addMemoryMoved(c.AgentID)
					}
					if isTerminalForMemory(*st) && s.endWorkerMemoryForItem(ctx, c.AgentID, item, "item "+*st) {
						addMemoryMoved(c.AgentID)
					}
				}
			}
		}

		// Collect NEED turns for holders of roots needing this item.
		held, order, err := s.heldNeeding(ctx, item, ent.NeededBy, ent.NeededByQualifiedIDs)
		if err != nil {
			return err
		}
		who := standingActor(ent.ChangedByName, ent.ChangedBy)
		for _, agentID := range order {
			agent, found, err := s.getAgent(ctx, agentID)
			if err != nil || !found || !hearsOf(agent, item) {
				continue
			}
			if ent.ChangedBy != nil && agent.CommissionedTokenSubject != nil && *ent.ChangedBy == *agent.CommissionedTokenSubject {
				continue
			}
			line := "(" + eventItemName(ent.QualifiedID, item, projectRef{}, ent.Number) + ", " + whichNeeds(held[agentID]) + ", moved to " + ent.Status
			if who != "" {
				line += " by " + who
			}
			line += ")"
			if _, ok := needLines[agentID]; !ok {
				needOrder = append(needOrder, agentID)
			}
			needLines[agentID] = append(needLines[agentID], line)
		}
	}

	for _, agentID := range moved {
		s.syncStandingAgentByID(ctx, agentID)
	}
	for _, agentID := range memoryMoved {
		s.reconcileWorkerMemoryForAgent(ctx, agentID)
	}
	for _, agentID := range gained {
		s.bringWorktrees(ctx, agentID, nil)
	}
	for _, agentID := range needOrder {
		text := strings.Join(needLines[agentID], "\n")
		if _, err := s.queueStandingTurn(ctx, agentID, eventID, text); err != nil {
			return err
		}
	}
	return nil
}

// OnStandingEntityCommented delivers COMMENTED turns, which name the commented
// item, to open claim holders of rootEntityId, @<name> mentions (mentioned), and neededBy root holders.
func (s *Service) OnStandingEntityCommented(ctx context.Context, eventID string, e EntityCommentedEvent) error {
	item, err := s.eventRef(ctx, e.EntityID, e.QualifiedID)
	if err != nil {
		return err
	}
	root, err := s.eventRef(ctx, deref(e.RootEntityID), e.RootQualifiedID)
	if err != nil {
		return err
	}
	if root.IsZero() {
		root = item
	}
	if root.IsZero() {
		return nil
	}
	project := projectRefOf(e.ProjectID, e.ProjectSlug)
	who := commentWho(e)
	told := map[uuid.UUID]bool{}
	tell := func(agent store.AgentWorktree, qid string) error {
		// qits-projects itself tells the agent that was dispatched on the root.
		if !hearsOf(agent, root) || told[agent.ID] {
			return nil
		}
		if e.ChangedBy != nil && agent.CommissionedTokenSubject != nil && *e.ChangedBy == *agent.CommissionedTokenSubject {
			return nil
		}
		told[agent.ID] = true
		_, err := s.queueStandingTurn(ctx, agent.ID, eventID, "("+who+" just commented on "+qid+")")
		return err
	}

	open, err := s.openClaimsOn(ctx, root)
	if err != nil {
		return err
	}
	for _, c := range open {
		agent, found, err := s.getAgent(ctx, c.AgentID)
		if err != nil {
			return err
		}
		if found {
			on := c.QualifiedID
			if !item.IsZero() && !item.Is(root) {
				on = eventItemName(e.QualifiedID, item, project, e.Number) + ", of " + on
			}
			if err := tell(agent, on); err != nil {
				return err
			}
		}
	}

	mentioned, err := s.mentioned(ctx, project, e.Mentions, item, root)
	if err != nil {
		return err
	}
	for _, agent := range mentioned {
		if err := tell(agent, eventItemName(e.QualifiedID, item, project, e.Number)); err != nil {
			return err
		}
	}

	// neededBy root holders.
	held, order, err := s.heldNeeding(ctx, item, e.NeededBy, e.NeededByQualifiedIDs)
	if err != nil {
		return err
	}
	for _, agentID := range order {
		if told[agentID] {
			continue
		}
		agent, found, err := s.getAgent(ctx, agentID)
		if err != nil {
			return err
		}
		if found {
			if err := tell(agent, eventItemName(e.QualifiedID, item, project, e.Number)+", "+whichNeeds(held[agentID])); err != nil {
				return err
			}
		}
	}
	return nil
}

// OnStandingEntityBlockChanged delivers BLOCK turns to neededBy root holders
// (unless cleared by a transition) and to the item's filer, never self or direct holder.
func (s *Service) OnStandingEntityBlockChanged(ctx context.Context, eventID string, e EntityBlockChangedEvent) error {
	item, err := s.eventRef(ctx, e.EntityID, e.QualifiedID)
	if err != nil || item.IsZero() {
		return err
	}
	direct, err := s.openClaimsOn(ctx, item)
	if err != nil {
		return err
	}
	holders := map[uuid.UUID]bool{}
	for _, c := range direct {
		holders[c.AgentID] = true
	}

	held, order, err := s.heldNeeding(ctx, item, e.NeededBy, e.NeededByQualifiedIDs)
	if err != nil {
		return err
	}
	tell := func(agent store.AgentWorktree, why string) error {
		if !hearsOf(agent, item) {
			return nil
		}
		if e.ChangedBy != nil && agent.CommissionedTokenSubject != nil && *e.ChangedBy == *agent.CommissionedTokenSubject {
			return nil
		}
		item := eventItemName(e.QualifiedID, item, projectRefOf(e.ProjectID, e.ProjectSlug), e.Number)
		who := standingActor(e.ChangedByName, e.ChangedBy)
		verb := "blocked"
		if !e.Blocked {
			verb = "unblocked"
		}
		line := "(" + item + ", " + why + ", was " + verb
		if who != "" {
			line += " by " + who
		}
		if e.Reason != nil && strings.TrimSpace(*e.Reason) != "" {
			line += ": " + strings.TrimSpace(*e.Reason)
		}
		line += ")"
		_, err := s.queueStandingTurn(ctx, agent.ID, eventID, line)
		return err
	}

	if !clearedByTransition(e) {
		for _, agentID := range order {
			agent, found, err := s.getAgent(ctx, agentID)
			if err != nil {
				return err
			}
			if found {
				if err := tell(agent, whichNeeds(held[agentID])); err != nil {
					return err
				}
			}
		}
	}

	if e.CreatedBy != nil && strings.TrimSpace(*e.CreatedBy) != "" {
		filer, err := s.q.FindActiveAgentByTokenSubject(ctx, strings.TrimSpace(*e.CreatedBy))
		if err == nil && isNamed(filer) && !holders[filer.ID] {
			if _, inHeld := held[filer.ID]; !inHeld {
				if err := tell(filer, "which you filed"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
