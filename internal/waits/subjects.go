package waits

import (
	"slices"
	"sort"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

// What a wait waits on (Java WaitSubjects, epic qits-1681): its subject, read
// out of its selection. Pure.

// The events a subject is read from.
const (
	ReleaseRequestStateChanged = "ReleaseRequestStateChanged"
	ReleaseRequestStepChanged  = "ReleaseRequestStepChanged"
	ReleaseRequestPhaseEnded   = "ReleaseRequestPhaseEnded"
	EntityTransitioned         = "EntityTransitioned"
	EntityCommented            = "EntityCommented"
	BranchDeliveryChanged      = "BranchDeliveryChanged"
)

const (
	pathStep  = "step"
	pathEvery = "everywhere"
	pathRepo  = "repository"
)

// Subject is a wait's parsed subject.
type Subject struct {
	Kind string
	// Ref is the value the selection names, as written; "" for OTHER and TIMER.
	Ref string
	// TargetStates are the states the selection waits for; empty when none.
	TargetStates []string
	// StatePath is BRANCH only: the event path its state is read at, step or
	// everywhere.
	StatePath string
	// Repository is BRANCH only: the repository every group names exactly; ""
	// when they name none or disagree.
	Repository string
	// Project is the slug of its project, named the same way.
	Project string
}

var (
	subjectOther  = Subject{Kind: apigen.WaitSubjectKindOther.String(), TargetStates: []string{}}
	subjectTimer  = Subject{Kind: apigen.WaitSubjectKindTimer.String(), TargetStates: []string{}}
	anyBranchStep = &Subject{Kind: apigen.WaitSubjectKindBranch.String(), TargetStates: []string{}, StatePath: pathStep}
)

type rule struct {
	kind        string
	refPaths    []string
	targetPaths []string
}

// releaseRequestId is read for the waits stored before qits-4928.
var rules = map[string]rule{
	ReleaseRequestStateChanged: {apigen.WaitSubjectKindReleaseRequest.String(), []string{"releaseRequestQualifiedId", "releaseRequestId"}, []string{"state"}},
	ReleaseRequestStepChanged:  {apigen.WaitSubjectKindCiRun.String(), []string{"stepRunId"}, []string{"state"}},
	EntityTransitioned:         {apigen.WaitSubjectKindWorkItem.String(), []string{"entities[].entityId"}, []string{"entities[].status"}},
	EntityCommented:            {apigen.WaitSubjectKindComments.String(), []string{"entityId"}, nil},
	BranchDeliveryChanged:      {apigen.WaitSubjectKindBranch.String(), []string{"branch"}, []string{pathStep, pathEvery}},
}

// ParseSubject is the subject a selection names: OTHER with no ref when it
// names none. A subject is recognised only when every group names the same
// ref, exactly, on the path its event carries the subject's id at.
func ParseSubject(s *selection.Selection) Subject {
	if s == nil || len(s.When) == 0 {
		return subjectOther
	}
	r, ok := rules[s.Event]
	if !ok {
		return subjectOther
	}
	var ref *string
	var targets []string
	everywhere := false
	var repositories, projects []*string
	for _, group := range s.When {
		var groupRef, groupRepo, groupProject *string
		for _, c := range group {
			if c.Path == pathRepo && c.Op == selection.Exact && groupRepo == nil {
				v := c.Value
				groupRepo = &v
			}
			if c.Path == pathProjectSlug && c.Op == selection.Exact && groupProject == nil {
				v := c.Value
				groupProject = &v
			}
			if c.Path == pathEvery && slices.Contains(r.targetPaths, pathEvery) && c.Op == selection.Exact {
				everywhere = true
			}
			if slices.Contains(r.refPaths, c.Path) {
				if c.Op != selection.Exact {
					return subjectOther
				}
				if groupRef != nil && *groupRef != c.Value {
					return subjectOther
				}
				v := c.Value
				groupRef = &v
			} else if slices.Contains(r.targetPaths, c.Path) && c.Op == selection.Exact && !slices.Contains(targets, c.Value) {
				targets = append(targets, c.Value)
			}
		}
		if groupRef == nil || (ref != nil && *ref != *groupRef) {
			return subjectOther
		}
		ref = groupRef
		if !slices.ContainsFunc(repositories, func(p *string) bool { return samePtr(p, groupRepo) }) {
			repositories = append(repositories, groupRepo)
		}
		if !slices.ContainsFunc(projects, func(p *string) bool { return samePtr(p, groupProject) }) {
			projects = append(projects, groupProject)
		}
	}
	if targets == nil {
		targets = []string{}
	}
	if r.kind != apigen.WaitSubjectKindBranch.String() {
		return Subject{Kind: r.kind, Ref: *ref, TargetStates: targets}
	}
	repo, project := "", ""
	if len(repositories) == 1 {
		repo = deref(repositories[0])
	}
	if len(projects) == 1 {
		project = deref(projects[0])
	}
	path := pathStep
	if everywhere {
		path = pathEvery
	}
	return Subject{Kind: r.kind, Ref: *ref, TargetStates: targets, StatePath: path, Repository: repo, Project: project}
}

// StepWaitRequest is the release request of a wait on its steps or on the end
// of its phases: the one
// every group names, exactly; "" otherwise. It only tells what an announced
// wait was about: ParseSubject, and so the lookup and the breaks, do not use it.
func StepWaitRequest(s *selection.Selection) string {
	if s == nil || s.Event != ReleaseRequestStepChanged && s.Event != ReleaseRequestPhaseEnded {
		return ""
	}
	request := ""
	for _, group := range s.When {
		named := false
		for _, c := range group {
			if c.Path != "releaseRequestQualifiedId" {
				continue
			}
			if c.Op != selection.Exact || c.Value == "" || (request != "" && request != c.Value) {
				return ""
			}
			request, named = c.Value, true
		}
		if !named {
			return ""
		}
	}
	return request
}

func samePtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// StateIn is the state the payload of event name says the subject is in;
// ok = false when the event does not name it (none of refs at its ref path)
// or carries no state for it. A nil subject reads a branch's step in any
// repository.
func StateIn(subject *Subject, name string, payload any, refs []string) (string, bool) {
	obj, isObj := payload.(map[string]any)
	if name == "" || !isObj {
		return "", false
	}
	known := map[string]bool{}
	for _, r := range refs {
		if r != "" {
			known[r] = true
		}
	}
	if len(known) == 0 {
		return "", false
	}
	has := func(field string) bool { v, ok := text(obj, field); return ok && known[v] }
	switch name {
	case ReleaseRequestStateChanged:
		if has("releaseRequestId") || has("releaseRequestQualifiedId") {
			return text(obj, "state")
		}
	case ReleaseRequestStepChanged:
		if has("stepRunId") {
			return text(obj, "state")
		}
	case EntityTransitioned:
		entities, _ := obj["entities"].([]any)
		for _, e := range entities {
			if eo, ok := e.(map[string]any); ok && (hasKnown(eo, pathEntityID, known) || hasKnown(eo, pathQualifiedID, known)) {
				return text(eo, "status")
			}
		}
	case BranchDeliveryChanged:
		if !has("branch") {
			return "", false
		}
		if subject == nil || subject.Kind != apigen.WaitSubjectKindBranch.String() {
			subject = anyBranchStep
		}
		if subject.Repository != "" {
			if v, ok := text(obj, pathRepo); !ok || v != subject.Repository {
				return "", false
			}
		}
		if subject.Project != "" {
			if v, ok := text(obj, pathProjectSlug); !ok || v != subject.Project {
				return "", false
			}
		}
		path := subject.StatePath
		if path == "" {
			path = pathStep
		}
		return text(obj, path)
	}
	return "", false
}

func hasKnown(obj map[string]any, field string, known map[string]bool) bool {
	v, ok := text(obj, field)
	return ok && known[v]
}

// text is a field's scalar value as Jackson's asText reads it; ok = false when
// it is absent, null or a container.
func text(obj map[string]any, field string) (string, bool) {
	v, ok := obj[field]
	if !ok || v == nil {
		return "", false
	}
	switch v.(type) {
	case map[string]any, []any:
		return "", false
	}
	return selection.AsString(v), true
}

// StepActive tells whether a release step run may still end: qits-release's
// states before SUCCEEDED, FAILED, SKIPPED, SUPERSEDED and OWED
// (queue.EndedStates there).
func StepActive(state string) bool {
	switch state {
	case "QUEUED", "STARTING", "LEASED", "RUNNING", "ENDING":
		return true
	}
	return false
}

// IsFinal tells whether state is final for kind; never for COMMENTS, OTHER,
// TIMER or no state.
func IsFinal(kind, state string) bool {
	if state == "" {
		return false
	}
	switch kind {
	case apigen.WaitSubjectKindReleaseRequest.String():
		return state == "FINALIZED" || state == "WITHDRAWN" || state == "OBSOLETE"
	case apigen.WaitSubjectKindCiRun.String():
		return !StepActive(state)
	case apigen.WaitSubjectKindWorkItem.String():
		return state == "DONE" || state == "DROPPED"
	case apigen.WaitSubjectKindBranch.String():
		return state == "LIVE" || state == "WITHDRAWN"
	}
	return false
}

// KindOf is a stored kind: "" stays "", an unknown name is OTHER.
func KindOf(stored *string) string {
	if stored == nil {
		return ""
	}
	switch *stored {
	case apigen.WaitSubjectKindReleaseRequest.String(), apigen.WaitSubjectKindCiRun.String(), apigen.WaitSubjectKindWorkItem.String(), apigen.WaitSubjectKindComments.String(), apigen.WaitSubjectKindBranch.String(), apigen.WaitSubjectKindOther.String(), apigen.WaitSubjectKindTimer.String():
		return *stored
	}
	return apigen.WaitSubjectKindOther.String()
}

// looksUp tells whether a subject of kind is looked up: never OTHER, a timer
// or none.
func looksUp(kind string) bool {
	return kind != "" && kind != apigen.WaitSubjectKindOther.String() && kind != apigen.WaitSubjectKindTimer.String()
}

// BranchRows are the rows of a branch's lookup a BRANCH wait reads: its
// repository's when it names one, else every row, but none that is known to
// be of another project than the one it names; oldest first.
func BranchRows(subject *Subject, b *Branch) []Delivery {
	if b == nil {
		return nil
	}
	repo, project := "", ""
	if subject != nil {
		repo, project = subject.Repository, subject.Project
	}
	var rows []Delivery
	for _, d := range b.Deliveries {
		if (repo == "" || d.Repository == repo) && (project == "" || d.ProjectSlug == "" || d.ProjectSlug == project) {
			rows = append(rows, d)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i].ChangedAt, rows[j].ChangedAt
		if a == nil || b == nil {
			return a == nil && b != nil
		}
		return a.Before(*b)
	})
	return rows
}

// BranchScopes are a BRANCH selection's subjects per repository: the groups
// that name the same one, or none, taken together. Most waits have one.
func BranchScopes(sel *selection.Selection) []Subject {
	if ParseSubject(sel).Kind != apigen.WaitSubjectKindBranch.String() {
		return nil
	}
	var repositories []string
	groups := map[string][][]selection.Condition{}
	for _, g := range sel.When {
		repo := ParseSubject(&selection.Selection{Event: sel.Event, When: [][]selection.Condition{g}}).Repository
		if groups[repo] == nil {
			repositories = append(repositories, repo)
		}
		groups[repo] = append(groups[repo], g)
	}
	scopes := make([]Subject, len(repositories))
	for i, repo := range repositories {
		scopes[i] = ParseSubject(&selection.Selection{Event: sel.Event, When: groups[repo]})
	}
	return scopes
}

// showsStep tells whether a repository's step may stand as the state of a wait
// with these scopes. Where they disagree on the repository, that is a step
// waited for there, or any step of a repository they name that is waited for
// nowhere else: the state has no repository beside it, so it would read as
// reached.
func showsStep(scopes []Subject, repository, step string) bool {
	if len(scopes) < 2 {
		return true
	}
	named, elsewhere := false, false
	for _, s := range scopes {
		waited := slices.Contains(s.TargetStates, step)
		if waited && (s.Repository == "" || s.Repository == repository) {
			return true
		}
		named = named || (s.Repository != "" && s.Repository == repository)
		elsewhere = elsewhere || waited
	}
	return named && !elsewhere
}

// groupMet tells whether what a lookup says, by path, meets a group as a
// whole. A group with a condition on anything else, or that names no target
// state, waits for its event. The ref holds: ParseSubject read it from every
// group.
func groupMet(r rule, group []selection.Condition, said map[string]any) bool {
	target := false
	for _, c := range group {
		if slices.Contains(r.refPaths, c.Path) {
			continue
		}
		v, ok := said[c.Path]
		if !ok || !selection.GroupMatches([]selection.Condition{{Path: "said", Op: c.Op, Value: c.Value}}, map[string]any{"said": v}) {
			return false
		}
		target = target || (c.Op == selection.Exact && slices.Contains(r.targetPaths, c.Path))
	}
	return target
}

// stateMeets tells whether a looked-up state meets one of the groups. It is
// for every kind but BRANCH, which BranchReading reads.
func stateMeets(sel *selection.Selection, state string) bool {
	if sel == nil || len(rules[sel.Event].targetPaths) != 1 {
		return false
	}
	r := rules[sel.Event]
	said := map[string]any{r.targetPaths[0]: state}
	return slices.ContainsFunc(sel.When, func(g []selection.Condition) bool { return groupMet(r, g, said) })
}

// saidBy is what a delivery's row says, by its event's paths. A path whose value is not known is left out:
// no condition on it holds.
func saidBy(d Delivery, everywhere string) map[string]any {
	said := map[string]any{pathRepo: d.Repository, pathStep: d.Step,
		"qualifiedId": d.QualifiedID, "runId": d.RunID, pathEvery: everywhere}
	for path, v := range said {
		if v == "" {
			said[path] = nil
		}
	}
	for path, v := range map[string]string{pathRepoID: d.repoID, pathProjectSlug: d.ProjectSlug} {
		if v != "" {
			said[path] = v
		}
	}
	return said
}

// BranchReading is what a branch's lookup says a BRANCH wait's subject state
// is, and the rows that meet one of its groups; none when no group is met. The
// state is everywhere for a wait targeting it, else the newest row that meets a
// group, else the newest that may stand for the wait.
//
// A wait on everywhere is not met by a row that broke (branchEarly): that
// may be old news of any repository.
func BranchReading(sel *selection.Selection, b *Branch) (Resolved, []Delivery) {
	subject := ParseSubject(sel)
	rows := BranchRows(&subject, b)
	everywhere := subject.StatePath == pathEvery
	scopes := BranchScopes(sel)
	var groups [][]selection.Condition
	if sel != nil {
		groups = sel.When
	}
	var met []Delivery
	var chosen Delivery
	metEverywhere := false
	for _, d := range rows {
		if len(met) == 0 && showsStep(scopes, d.Repository, d.Step) {
			chosen = d
		}
		said, byStep := saidBy(d, b.Everywhere), false
		for _, g := range groups {
			if !groupMet(rules[BranchDeliveryChanged], g, said) {
				continue
			}
			if slices.ContainsFunc(g, func(c selection.Condition) bool { return c.Path == pathEvery && c.Op == selection.Exact }) {
				metEverywhere = true
			} else if !everywhere || !slices.Contains(branchEarly, d.Step) {
				byStep = true
			}
		}
		if byStep {
			met, chosen = append(met, d), d
		}
	}
	read := Resolved{State: chosen.Step, StateAt: chosen.ChangedAt, Branch: b}
	if metEverywhere {
		met = rows
	}
	if metEverywhere || (everywhere && len(met) == 0) {
		read.State, read.StateAt = "", nil
		if b != nil {
			read.State = b.Everywhere
		}
		for _, d := range rows {
			if read.State != "" && d.Step == read.State && d.ChangedAt != nil {
				read.StateAt = d.ChangedAt
			}
		}
	}
	return read, met
}
