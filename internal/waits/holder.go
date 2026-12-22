package waits

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apijson"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// /waits is the three wait APIs as one: the caller names the holder, or its
// token does. Then the rules of that holder's own API decide, by the same
// code. A caller can do here only what it can do there.

const anyWaits = "/workspaces/api/waits"

const (
	bothHolders = "A wait belongs to one agent or to one project's desk: give `agent` or `desk`, not both."
	noHolder    = "No holder: name an `agent` or a `desk`. This credential is not that of an agent, a desk or a project's long-running agent."
	desksOnly   = "This credential's roles do not allow a desk's waits."

	codeBroken = "WAIT_BROKEN"
)

// holder is whose waits a request is about, once the caller may act for it.
type holder struct {
	agent   uuid.UUID // of an agent
	desk    uuid.UUID // of a project's desk
	subject string    // of a project's long-running agent, with its project
	project uuid.UUID
}

// holderOf is the named agent or desk, else the one of the caller's token. It
// answers a caller that may not act for the holder itself.
func (s *Service) holderOf(w http.ResponseWriter, r *http.Request, agent, desk string) (holder, bool) {
	refuse := func(err error) (holder, bool) { s.fail(w, r, err); return holder{}, false }
	agent, desk = javaTrim(agent), javaTrim(desk)
	if agent != "" && desk != "" {
		return refuse(badRequest(bothHolders))
	}
	if agent == "" && desk == "" {
		agent, desk = holderOfToken(r)
	}
	switch {
	case agent != "":
		r.SetPathValue("agentId", agent)
		id, ok := s.authorizedAgent(w, r)
		return holder{agent: id}, ok
	case desk != "":
		// The desks' API admits these roles only: a project's agents have its project claim too.
		if !hasRole(r, roleAdmin, roleSystem, roleDeskAdmin) {
			return refuse(forbidden(desksOnly))
		}
		r.SetPathValue("projectId", desk)
		id, ok := s.authorizedDesk(w, r)
		return holder{desk: id}, ok
	}
	subject, project, ok := projectAgent(r)
	if !ok {
		return refuse(badRequest(noHolder))
	}
	return holder{subject: subject, project: project}, true
}

// holderOfToken is the agent or the desk's project that the caller's token is
// of; neither for any other caller.
func holderOfToken(r *http.Request) (agent, desk string) {
	if id, ok := uuidOf(strings.TrimSpace(claim(r, "agent"))); ok {
		return id.String(), ""
	}
	kind := claim(r, "context_kind")
	if kind == "desk-session" || kind == "desk-delivery" || hasRole(r, roleDeskAdmin) {
		if id, ok := uuidOf(strings.TrimSpace(claim(r, "project"))); ok {
			return "", id.String()
		}
	}
	return "", ""
}

// heldView is a wait as its holder's own API shows it.
func heldView(w store.AgentWait) any {
	if w.ProjectAgentSubject != nil {
		return projectAgentViewOf(w)
	}
	return ViewOf(w)
}

type declaredView struct {
	View
	Note string `json:"note"`
}

type declaredProjectAgentView struct {
	ProjectAgentView
	Note string `json:"note"`
}

func (s *Service) createWait(w http.ResponseWriter, r *http.Request) {
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	agent, _ := scalar(b.Agent)
	desk, _ := scalar(b.Desk)
	h, ok := s.holderOf(w, r, deref(agent), deref(desk))
	if !ok {
		return
	}
	created, err := s.declareFor(r.Context(), h, b, principal(r))
	if err == nil && created.State == store.WaitBroken {
		err = conflict(codeBroken, "The wait was declared but is already BROKEN: "+deref(created.BrokenReason)+
			"; nothing will fire it, so do not end the turn waiting for it.")
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	note := noteOf(created, b)
	if created.ProjectAgentSubject != nil {
		apijson.Write(w, http.StatusCreated, declaredProjectAgentView{projectAgentViewOf(created), note})
		return
	}
	apijson.Write(w, http.StatusCreated, declaredView{ViewOf(created), note})
}

func (s *Service) declareFor(ctx context.Context, h holder, b createBody, waiter string) (store.AgentWait, error) {
	// The body's own checks first: they cost no call to qits-projects.
	if h.subject != "" && workOf(b) == "" {
		return store.AgentWait{}, badRequest("a project agent's wait names its work item: work")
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
		work, workID, err := s.workOfProjectAgent(ctx, h.project, workOf(b))
		if err != nil {
			return store.AgentWait{}, err
		}
		return s.CreateForProjectAgent(ctx, h.subject, h.project, workID, work.QualifiedID, d)
	case h.desk != uuid.Nil:
		return s.CreateForDesk(ctx, h.desk, d, waiter)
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
		if m := itemOfBranch.FindStringSubmatch(javaTrim(*branch)); m != nil {
			return m[1]
		}
	}
	return ""
}

func (s *Service) workOfProjectAgent(ctx context.Context, project uuid.UUID, ref string) (WorkItem, uuid.UUID, error) {
	item, err := s.RequireProjectAgentWork(ctx, project, ref)
	if err != nil {
		return item, uuid.Nil, err
	}
	id, err := uuid.Parse(item.ID)
	if err != nil {
		err = errors.New("qits-projects named work item " + ref + " by '" + item.ID + "'.")
	}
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
		groups = append(groups, []selection.Condition{{Path: "entities[].entityId", Op: selection.Exact, Value: item.ID},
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
	open := w.State == store.WaitOpen
	subject, waiting := "", "for its outcome"
	switch branch, _ := scalar(b.Branch); {
	case branch != nil:
		subject = "branch " + bounded(javaTrim(*branch), maxValueShown)
		if repository, _ := scalar(b.Repository); repository != nil && !javaBlank(*repository) {
			subject += " in " + bounded(javaTrim(*repository), maxValueShown)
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
		case w.State == store.WaitMatched:
			lines = append(lines, subject+" is already "+now+".")
		}
	}
	wakes := "when it fires or times out"
	if w.Selection == nil {
		wakes = "when the time comes"
	}
	switch {
	case open:
		lines = append(lines, "Declared. End your turn now: you get a new turn "+wakes+". Do not poll.")
	case w.State == store.WaitMatched:
		lines = append(lines, "Matched already when declared: carry on, there is nothing to wait for.")
	default:
		lines = append(lines, "Already "+w.State+": carry on, there is nothing to wait for.")
	}
	return strings.Join(lines, "\n")
}

func (s *Service) listWaits(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	h, ok := s.holderOf(w, r, q.Get("agent"), q.Get("desk"))
	if !ok {
		return
	}
	rows, err := s.waitsOf(r.Context(), h, q.Get("state"), q.Get("work"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := waitList[any]{Waits: make([]any, 0, len(rows))}
	for _, row := range rows {
		out.Waits = append(out.Waits, heldView(row))
	}
	apijson.Write(w, http.StatusOK, out)
}

// waitsOf are the holder's waits. Only a project agent's are held for a work
// item, so only they are narrowed to one.
func (s *Service) waitsOf(ctx context.Context, h holder, state, work string) ([]store.AgentWait, error) {
	in, err := stateOf(state)
	if err != nil {
		return nil, err
	}
	switch {
	case h.subject != "":
		var item *uuid.UUID
		if id, ok := uuidOf(javaTrim(work)); ok {
			item = &id
		} else if !javaBlank(work) {
			_, id, err := s.workOfProjectAgent(ctx, h.project, work)
			if err != nil {
				return nil, err
			}
			item = &id
		}
		return s.ListForProjectAgent(ctx, h.subject, h.project, item, in)
	case h.desk != uuid.Nil:
		return s.ListForDesk(ctx, h.desk, in)
	}
	return s.List(ctx, h.agent, in)
}

func (s *Service) cancelWait(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	h, ok := s.holderOf(w, r, q.Get("agent"), q.Get("desk"))
	if !ok {
		return
	}
	id, ok := waitIDOf(w, r)
	if !ok {
		return
	}
	var cancelled store.AgentWait
	var err error
	switch {
	case h.subject != "":
		cancelled, err = s.CancelForProjectAgent(r.Context(), h.subject, h.project, id)
	case h.desk != uuid.Nil:
		cancelled, err = s.CancelForDesk(r.Context(), h.desk, id)
	default:
		cancelled, err = s.Cancel(r.Context(), h.agent, id)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusOK, heldView(cancelled))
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
