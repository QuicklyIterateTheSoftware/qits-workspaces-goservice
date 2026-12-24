package waits

import (
	"slices"
	"sort"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

// What a wait waits on (Java WaitSubjects, epic qits-1681): its subject, read
// out of its selection. Pure.

// The subject kinds (Java WaitSubjects.Kind).
const (
	KindReleaseRequest = "RELEASE_REQUEST"
	// KindCIRun is a CI step run of a release request at qits-release
	// (qits-4063); the kind keeps the name it had when qits-ci ran them.
	KindCIRun    = "CI_RUN"
	KindWorkItem = "WORK_ITEM"
	KindComments = "COMMENTS"
	KindBranch   = "BRANCH"
	KindOther    = "OTHER"
	KindTimer    = "TIMER"
)

// The events a subject is read from.
const (
	ReleaseRequestStateChanged = "ReleaseRequestStateChanged"
	ReleaseRequestStepChanged  = "ReleaseRequestStepChanged"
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
}

var (
	subjectOther  = Subject{Kind: KindOther, TargetStates: []string{}}
	subjectTimer  = Subject{Kind: KindTimer, TargetStates: []string{}}
	anyBranchStep = &Subject{Kind: KindBranch, TargetStates: []string{}, StatePath: pathStep}
)

type rule struct {
	kind        string
	refPaths    []string
	targetPaths []string
}

var rules = map[string]rule{
	ReleaseRequestStateChanged: {KindReleaseRequest, []string{"releaseRequestQualifiedId", "releaseRequestId"}, []string{"state"}},
	ReleaseRequestStepChanged:  {KindCIRun, []string{"stepRunId"}, []string{"state"}},
	EntityTransitioned:         {KindWorkItem, []string{"entities[].entityId"}, []string{"entities[].status"}},
	EntityCommented:            {KindComments, []string{"entityId"}, nil},
	BranchDeliveryChanged:      {KindBranch, []string{"branch"}, []string{pathStep, pathEvery}},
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
	var repositories []*string
	for _, group := range s.When {
		var groupRef, groupRepo *string
		for _, c := range group {
			if c.Path == pathRepo && c.Op == selection.Exact && groupRepo == nil {
				v := c.Value
				groupRepo = &v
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
	}
	if targets == nil {
		targets = []string{}
	}
	if r.kind != KindBranch {
		return Subject{Kind: r.kind, Ref: *ref, TargetStates: targets}
	}
	repo := ""
	if len(repositories) == 1 && repositories[0] != nil {
		repo = *repositories[0]
	}
	path := pathStep
	if everywhere {
		path = pathEvery
	}
	return Subject{Kind: r.kind, Ref: *ref, TargetStates: targets, StatePath: path, Repository: repo}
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
		if subject == nil || subject.Kind != KindBranch {
			subject = anyBranchStep
		}
		if subject.Repository != "" {
			if v, ok := text(obj, pathRepo); !ok || v != subject.Repository {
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
	case KindReleaseRequest:
		return state == "FINALIZED" || state == "WITHDRAWN" || state == "OBSOLETE"
	case KindCIRun:
		return !StepActive(state)
	case KindWorkItem:
		return state == "DONE" || state == "DROPPED"
	case KindBranch:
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
	case KindReleaseRequest, KindCIRun, KindWorkItem, KindComments, KindBranch, KindOther, KindTimer:
		return *stored
	}
	return KindOther
}

// looksUp tells whether a subject of kind is looked up: never OTHER, a timer
// or none.
func looksUp(kind string) bool { return kind != "" && kind != KindOther && kind != KindTimer }

// BranchRows are the rows of a branch's lookup a BRANCH wait reads: its
// repository's when it names one, else every row; oldest first.
func BranchRows(subject *Subject, b *Branch) []Delivery {
	if b == nil {
		return nil
	}
	repo := ""
	if subject != nil {
		repo = subject.Repository
	}
	var rows []Delivery
	for _, d := range b.Deliveries {
		if repo == "" || d.Repository == repo {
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

// BranchReading is what a branch's lookup says a BRANCH wait's subject state
// is, as its events would: everywhere for a wait targeting it, else its
// repository's row, or the newest row in a target state, else the newest row.
func BranchReading(subject *Subject, targets []string, b *Branch) Resolved {
	rows := BranchRows(subject, b)
	var state string
	var at *time.Time
	if subject != nil && subject.StatePath == pathEvery {
		if b != nil {
			state = b.Everywhere
		}
		for _, r := range rows {
			if state != "" && r.Step == state && r.ChangedAt != nil {
				at = r.ChangedAt
			}
		}
	} else if len(rows) > 0 {
		chosen := rows[len(rows)-1]
		for _, r := range rows {
			if slices.Contains(targets, r.Step) {
				chosen = r
			}
		}
		state, at = chosen.Step, chosen.ChangedAt
	}
	return Resolved{State: state, StateAt: at, Branch: b}
}
