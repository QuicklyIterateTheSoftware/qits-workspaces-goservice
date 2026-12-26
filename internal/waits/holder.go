package waits

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// /waits is the three wait APIs as one: the caller names the holder, or its
// token does. Then the rules of that holder's own API decide, by the same
// code. A caller can do here only what it can do there.

const (
	bothHolders = "A wait belongs to one agent or to one project's desk: give `agent` or `desk`, not both."
	noHolder    = "No holder: name an `agent` or a `desk`. This credential is not that of an agent, a desk or a project's long-running agent."
	noDeskItem  = "A desk's waits are held for no work item: leave out `work`."
	desksOnly   = "This credential's roles do not allow a desk's waits."

	codeBroken = "WAIT_BROKEN"
)

// holder is whose waits a request is about, once the caller may act for it.
type holder struct {
	agent   uuid.UUID // of an agent
	desk    uuid.UUID // of a project's desk
	subject string    // of a project's long-running agent, with its project
	project uuid.UUID
	// Of a long-running agent whose token names no project: the slug of its project, "" when its row
	// has none, and that its waits may be for an item of any project.
	slug    string
	anyItem bool
}

// holderOf is the named agent or desk, else the one of the caller's token,
// once the caller may act for it. writes says that the call is no read.
func (s *Service) holderOf(ctx context.Context, agent, desk string, writes bool) (holder, error) {
	agent, desk = javaTrim(agent), javaTrim(desk)
	if agent != "" && desk != "" {
		return holder{}, badRequest(bothHolders)
	}
	if agent == "" && desk == "" {
		if agent, desk = holderOfToken(ctx); agent == "" && desk == "" && holdsPlatformWaits(ctx) {
			if !hasRole(ctx, roleDeskAdmin) {
				return holder{}, forbidden(desksOnly)
			}
			id, err := s.platformProject(ctx)
			return holder{desk: id}, err
		}
	}
	switch {
	case agent != "":
		id, err := s.authorizedAgent(ctx, agent, writes)
		return holder{agent: id}, err
	case desk != "":
		// The desks' API admits these roles only: a project's agents have its project claim too.
		if !hasRole(ctx, roleAdmin, roleSystem, roleDeskAdmin) {
			return holder{}, forbidden(desksOnly)
		}
		id, err := s.authorizedDesk(ctx, desk)
		return holder{desk: id}, err
	}
	h, ok, err := s.projectAgent(ctx)
	if err == nil && !ok {
		err = badRequest(noHolder)
	}
	return h, err
}

// holderOfToken is the agent or the desk's project that the caller's token is
// of; neither for any other caller, a desk whose token names no project
// (holdsPlatformWaits) among them.
func holderOfToken(ctx context.Context) (agent, desk string) {
	if id, ok := uuidOf(strings.TrimSpace(claim(ctx, "agent"))); ok {
		return id.String(), ""
	}
	kind := claim(ctx, "context_kind")
	if kind == "desk-session" || kind == "desk-delivery" || hasRole(ctx, roleDeskAdmin) {
		if id, ok := uuidOf(strings.TrimSpace(claim(ctx, "project"))); ok {
			return "", id.String()
		}
	}
	return "", ""
}

// heldView is a wait as its holder's own API shows it. Its selection is JSON,
// or text when the stored one is not JSON.
func heldView(w store.AgentWait) apigen.HeldWait {
	v := apigen.HeldWait{ID: w.ID.String(), Label: w.Label, State: enum.Of(apigen.ParseAgentWaitState, w.State), CreatedAt: instantOf(&w.CreatedAt),
		ExpiresAt: instantOf(w.ExpiresAt), MatchedEventID: w.MatchedEventID, ClosedAt: instantOf(w.ClosedAt),
		SubjectKind: enum.Ptr(apigen.ParseWaitSubjectKind, w.SubjectKind), SubjectRef: w.SubjectRef,
		SubjectQualifiedID: w.SubjectQualifiedID, SubjectProjectSlug: w.SubjectProjectSlug, TargetStates: targetStatesOf(w.TargetStates),
		SubjectState: w.SubjectState, SubjectStateAt: instantOf(w.SubjectStateAt), SubjectExpectedBy: instantOf(w.SubjectExpectedBy),
		SubjectError: w.SubjectError, BrokenReason: w.BrokenReason, Selection: json.RawMessage("null"),
		AgentID: nil}
	if w.AgentID != nil {
		v.AgentID = ptr(w.AgentID.String())
	}
	if w.Selection != nil {
		if v.Selection = textOf(*w.Selection); json.Valid([]byte(*w.Selection)) {
			v.Selection = json.RawMessage(*w.Selection)
		}
	}
	if w.ProjectAgentSubject != nil {
		v.Work = nameOrNull(w.WorkQualifiedID)
	} else {
		if w.WorkQualifiedID != nil {
			v.Work = textOf(*w.WorkQualifiedID)
		}
	}
	return v
}

func nameOrNull(s *string) json.RawMessage {
	if s == nil {
		return json.RawMessage("null")
	}
	return textOf(*s)
}

func (a API) createWait(ctx context.Context, call apigen.CreateWaitCall) (none apigen.CreateWaitAnswer, _ error) {
	b, err := readBody(call.Body)
	if err != nil {
		return none, err
	}
	agent, _ := scalar(b.Agent)
	desk, _ := scalar(b.Desk)
	h, err := a.Service.holderOf(ctx, deref(agent), deref(desk), true)
	if err != nil {
		return none, err
	}
	created, err := a.Service.declareFor(ctx, h, b, principal(ctx))
	if err == nil && created.State == apigen.AgentWaitStateBroken.String() {
		err = conflict(codeBroken, "The wait was declared but is already BROKEN: "+deref(created.BrokenReason)+
			"; nothing will fire it, so do not end the turn waiting for it.")
	}
	if err != nil {
		return none, err
	}
	v := heldView(created)
	return apigen.CreateWait201(apigen.DeclaredWait{ID: v.ID, AgentID: v.AgentID, Label: v.Label, Selection: v.Selection, State: v.State,
		CreatedAt: v.CreatedAt, ExpiresAt: v.ExpiresAt, MatchedEventID: v.MatchedEventID, ClosedAt: v.ClosedAt, SubjectKind: v.SubjectKind,
		SubjectRef: v.SubjectRef, SubjectQualifiedID: v.SubjectQualifiedID, SubjectProjectSlug: v.SubjectProjectSlug, TargetStates: v.TargetStates,
		SubjectState: v.SubjectState, SubjectStateAt: v.SubjectStateAt, SubjectExpectedBy: v.SubjectExpectedBy,
		SubjectError: v.SubjectError, BrokenReason: v.BrokenReason, Work: v.Work, Note: noteOf(created, b)}), nil
}

func (s *Service) declareFor(ctx context.Context, h holder, b createBody, waiter string) (store.AgentWait, error) {
	// The body's own checks first: they cost no call to qits-projects.
	if h.subject != "" && workOf(b) == "" {
		return store.AgentWait{}, badRequest("a project agent's wait names its work item: work")
	}
	named, _ := scalar(b.Work)
	if h.desk != uuid.Nil && !javaBlank(deref(named)) {
		return store.AgentWait{}, badRequest(noDeskItem)
	}
	d, err := s.declaration(ctx, b)
	if err != nil {
		return store.AgentWait{}, err
	}
	item, _ := scalar(b.WorkItem)
	switch {
	case item == nil && len(b.Statuses) > 0:
		return store.AgentWait{}, badRequest("`statuses` belong to a wait on a work item; name its `workItem`.")
	case item != nil && d.Selection != nil:
		return store.AgentWait{}, badRequest("A wait is on one thing: give `workItem`, `branch`, `releaseRequest` or `selection`.")
	case item != nil:
		if err := s.reaching(ctx, &d, javaTrim(*item), b.Statuses); err != nil {
			return store.AgentWait{}, err
		}
	}
	switch {
	case h.subject != "":
		work, workID, err := s.workOfProjectAgent(ctx, h, workOf(b))
		if err != nil {
			return store.AgentWait{}, err
		}
		return s.CreateForProjectAgent(ctx, h.subject, h.project, workID, work.QualifiedID, h.slugFor(work), d)
	case h.desk != uuid.Nil:
		return s.CreateForDesk(ctx, h.desk, d, waiter)
	}
	if !javaBlank(deref(named)) {
		// What the caller names must be right; Create finds the default.
		if d.Work, err = s.workOfAgent(ctx, h.agent, *named); err != nil {
			return store.AgentWait{}, err
		}
	}
	return s.Create(ctx, h.agent, d)
}

// workOf is the item a project agent's wait is held for: `work`, else the item
// the wait is on, else the one its branch names (ticket/<id>, epic/<id>).
func workOf(b createBody) string {
	for _, field := range [][]byte{b.Work, b.WorkItem} {
		if given, _ := scalar(field); given != nil && !javaBlank(*given) {
			return *given
		}
	}
	if branch, _ := scalar(b.Branch); branch != nil {
		return itemNamedBy(*branch)
	}
	return ""
}

// slugFor is the slug of the project agent's project, "" when it is not known here. An item of the
// project its token names says it.
func (h holder) slugFor(item WorkItem) string {
	if h.anyItem {
		return h.slug
	}
	return item.ProjectSlug
}

func (s *Service) workOfProjectAgent(ctx context.Context, h holder, ref string) (WorkItem, *uuid.UUID, error) {
	item, err := s.requireProjectAgentWork(ctx, h, ref)
	if err != nil {
		return item, nil, err
	}
	id, err := item.uuid()
	return item, id, err
}

// reaching makes d the wait for a work item to reach one of the statuses. A
// status its archetype does not have is refused: that wait could never fire.
func (s *Service) reaching(ctx context.Context, d *Declaration, ref string, statuses []string) error {
	var wanted []string
	for _, status := range statuses {
		if status = strings.ToUpper(javaTrim(status)); status != "" && !slices.Contains(wanted, status) {
			wanted = append(wanted, status)
		}
	}
	switch {
	case ref == "":
		return badRequest("Name the work item: its id, like qits-123.")
	case len(wanted) == 0:
		return badRequest("Name the `statuses` to wait for, such as VERIFIED.")
	case len(wanted) > selection.MaxGroups:
		return badRequest("There are " + strconv.Itoa(len(wanted)) + " statuses; the most is " + strconv.Itoa(selection.MaxGroups) + ".")
	case s.WorkItems == nil || s.Lifecycles == nil:
		return errors.New("no work item lookup is configured; " + ref + " cannot be read")
	}
	item, found, err := s.WorkItems.FindWorkItem(ctx, ref)
	if err != nil {
		return err
	}
	if !found {
		return notFound("Work item not found: " + bounded(ref, maxEcho))
	}
	all, err := s.Lifecycles.Lifecycles(ctx)
	if err != nil {
		return err
	}
	name := item.QualifiedID
	if name == "" {
		name = ref
	}
	lifecycle := all[item.Archetype]
	if len(lifecycle) == 0 {
		return badRequest(name + " is of the archetype " + item.Archetype + ", which has no lifecycle, so it has no status to wait for. Nothing was declared.")
	}
	var unknown []string
	var groups [][]selection.Condition
	for _, status := range wanted {
		if !slices.Contains(lifecycle, status) {
			unknown = append(unknown, status)
		}
		groups = append(groups, []selection.Condition{{Path: "entities[].entityId", Op: selection.Exact, Value: cmp.Or(item.ID, item.QualifiedID)},
			{Path: "entities[].status", Op: selection.Exact, Value: status}})
	}
	if len(unknown) > 0 {
		return badRequest(name + " is of the archetype " + item.Archetype + ", which has no status " + bounded(strings.Join(unknown, ", "), maxEcho) +
			": a wait for it could never fire. Its statuses are " + strings.Join(lifecycle, ", ") + ". Nothing was declared.")
	}
	sel, err := selection.New("EntityTransitioned", groups)
	if err != nil {
		return badRequest("Invalid selection: " + err.Error())
	}
	d.Selection = &sel
	if d.Label == nil || javaBlank(*d.Label) {
		d.Label = ptr(name + " to reach " + strings.Join(wanted, " or "))
	}
	return nil
}

// noteOf tells the holder what to do now, and where a preset's subject stands.
func noteOf(w store.AgentWait, b createBody) string {
	open := w.State == apigen.AgentWaitStateOpen.String()
	subject, waiting, everyProject := "", "for its outcome", false
	switch branch, _ := scalar(b.Branch); {
	case branch != nil:
		subject = "branch " + bounded(javaTrim(*branch), maxValueShown)
		if repository, _ := scalar(b.Repository); repository != nil && !javaBlank(*repository) {
			subject += " in " + bounded(javaTrim(*repository), maxValueShown)
		}
		if project := javaTrim(b.Project); project != "" {
			subject += " of project " + bounded(project, maxValueShown)
		} else {
			everyProject = true
		}
		until, _ := scalar(b.Until)
		if waiting = "until live"; until != nil && !javaBlank(*until) {
			waiting = "until " + strings.ToLower(javaTrim(*until))
		}
	case isPreset(w):
		request, _ := scalar(b.ReleaseRequest)
		if subject = javaTrim(deref(request)); wholeUUID.MatchString(subject) {
			subject = "release request " + strings.ToLower(subject[:8])
		}
	}
	var lines []string
	if subject != "" {
		if w.SubjectError != nil {
			lines = append(lines, "Cannot read where "+subject+" stands ("+*w.SubjectError+"); waiting anyway.")
		}
		switch now := deref(w.SubjectState); {
		case now == "":
		case open && slices.Contains([]string{"REJECTED", "CONFLICTED", "FAILED"}, now):
			lines = append(lines, subject+" is "+now+" now; waiting for its next outcome.")
		case open:
			lines = append(lines, subject+" is "+now+" now; waiting "+waiting+".")
		case w.State == apigen.AgentWaitStateMatched.String():
			lines = append(lines, subject+" is already "+now+".")
		}
	}
	if everyProject {
		lines = append(lines, "No project is named, so every project counts.")
	}
	wakes := "when it fires or times out"
	if w.Selection == nil {
		wakes = "when the time comes"
	}
	switch {
	case open:
		lines = append(lines, "Declared. End your turn now: you get a new turn "+wakes+". Do not poll.")
	case w.State == apigen.AgentWaitStateMatched.String():
		lines = append(lines, "Matched already when declared: carry on, there is nothing to wait for.")
	default:
		lines = append(lines, "Already "+w.State+": carry on, there is nothing to wait for.")
	}
	return strings.Join(lines, "\n")
}

func (a API) listWaits(ctx context.Context, call apigen.ListWaitsCall) (none apigen.ListWaitsAnswer, _ error) {
	h, err := a.Service.holderOf(ctx, call.Agent(), call.Desk(), false)
	if err != nil {
		return none, err
	}
	rows, err := a.Service.waitsOf(ctx, h, calls.QueryText(ctx, "state"), call.Work())
	out := apigen.HeldWaits{Waits: make([]apigen.HeldWait, 0, len(rows))}
	for _, row := range rows {
		out.Waits = append(out.Waits, heldView(row))
	}
	return apigen.ListWaits200(out), err
}

// ownAgentOf is the agent that a project's long-running agent is in this
// service, nil for none. Its token names no agent in its claim agent, so the
// credential's subject finds it, as RequireOwnAgent checks it.
func (s *Service) ownAgentOf(ctx context.Context, h holder) (*uuid.UUID, error) {
	if h.subject == "" {
		return nil, nil
	}
	a, err := s.q.FindActiveAgentByTokenSubject(ctx, h.subject)
	if isNoRows(err) || (err == nil && a.Kind != apigen.AgentKindStanding.String()) {
		return nil, nil
	}
	return &a.ID, err
}

// waitsOf are the holder's waits, all or those held for a work item. A
// long-running agent holds some as an agent and some as its project's agent
// (qits-5106): the CLI in its container declares the former, the MCP server
// the latter. Both wake it, so it sees both.
func (s *Service) waitsOf(ctx context.Context, h holder, state, work string) ([]store.AgentWait, error) {
	in, err := stateOf(state)
	if err != nil {
		return nil, err
	}
	switch {
	case h.subject != "":
		own, err := s.ownAgentOf(ctx, h)
		if err != nil {
			return nil, err
		}
		item, err := s.itemOf(ctx, h, work)
		if err != nil && own != nil {
			item, err = s.itemOfAgent(ctx, *own, work) // which may be of any archetype
		}
		if err != nil {
			return nil, err
		}
		rows, err := s.ListForProjectAgent(ctx, h.subject, h.project, item, in)
		if err != nil || own == nil {
			return rows, err
		}
		asAgent, err := s.List(ctx, *own, item, in)
		rows = append(rows, asAgent...)
		slices.SortStableFunc(rows, func(a, b store.AgentWait) int { return b.CreatedAt.Compare(a.CreatedAt) })
		return rows, err
	case h.desk != uuid.Nil:
		if !javaBlank(work) {
			return nil, badRequest(noDeskItem)
		}
		return s.ListForDesk(ctx, h.desk, in)
	}
	item, err := s.itemOfAgent(ctx, h.agent, work)
	if err != nil {
		return nil, err
	}
	return s.List(ctx, h.agent, item, in)
}

func (a API) cancelWait(ctx context.Context, call apigen.CancelWaitCall) (none apigen.CancelWaitAnswer, _ error) {
	h, err := a.Service.holderOf(ctx, call.Agent(), call.Desk(), true)
	if err != nil {
		return none, err
	}
	id, err := waitID(call.WaitID())
	if err != nil {
		return none, err
	}
	if own, err := a.Service.ownAgentOf(ctx, h); err != nil {
		return none, err
	} else if own != nil {
		// What its list shows, it may cancel.
		if _, err := a.Service.Get(ctx, *own, id); err == nil {
			h = holder{agent: *own}
		}
	}
	var cancelled store.AgentWait
	switch {
	case h.subject != "":
		cancelled, err = a.Service.CancelForProjectAgent(ctx, h.subject, h.project, id)
	case h.desk != uuid.Nil:
		cancelled, err = a.Service.CancelForDesk(ctx, h.desk, id)
	default:
		cancelled, err = a.Service.Cancel(ctx, h.agent, id)
	}
	return apigen.CancelWait200(heldView(cancelled)), err
}

var (
	shortDuration = regexp.MustCompile(`^(?:[0-9]{1,9}[dhms])+$`)
	durationPart  = regexp.MustCompile(`([0-9]+)([dhms])`)
)

// parseDuration takes 30m, 2h, 1h30m and 1d beside ISO-8601.
func parseDuration(given string) (jduration, bool) {
	lower := strings.ToLower(given)
	if !shortDuration.MatchString(lower) || len(lower) > maxEcho {
		return parseISODuration(given)
	}
	var total int64
	for _, part := range durationPart.FindAllStringSubmatch(lower, -1) {
		n, _ := strconv.ParseInt(part[1], 10, 64)
		total += n * map[string]int64{"d": 86400, "h": 3600, "m": 60, "s": 1}[part[2]]
	}
	return jduration{total, 0}, true
}
