package waits

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The presets (qits-3651): the create door composes a wait from `branch`
// (with `repository` and `until`) or from `releaseRequest`, so the CLI, the
// MCP server and the platform's own membership wait (qits-3636) declare the
// same thing by the same rules, instead of each writing its selection.
//
// A preset wait differs from one declared by its selection in two ways:
//   - It never fires on an outcome that predates it. A REJECTED, CONFLICTED or
//     FAILED (the outcomes a push or a refold leaves behind) that its lookup
//     or its look-back finds at the declaration is old news: the waiter is
//     waiting for the next one. For the wait that answers for an add of the
//     branch, everything after the add is news (qits-5060, joinoutcome.go).
//     A final state (FINALIZED, LIVE) still answers at once, and a final
//     state it does not wait for (WITHDRAWN, OBSOLETE) still breaks it.
//   - Its close names the outcome: the turn says which state it closed on and
//     what that means, and ProjectAgentWaitClosed carries it as `outcome`.

// The presets, as stored in agent_wait.preset.
const (
	PresetBranch         = "BRANCH"
	PresetReleaseRequest = "RELEASE_REQUEST"
)

// The --until values of a branch wait.
const (
	UntilJoined   = "joined"
	UntilReleased = "released"
	UntilLive     = "live"
	UntilFailed   = "failed"
)

// releaseRequestOutcomes are what a release request wait closes on: success
// (FINALIZED: after the deployment for a deployable, at the release
// otherwise) and the three a fix or a refold may follow.
var releaseRequestOutcomes = []string{"FINALIZED", "REJECTED", "CONFLICTED", "FAILED"}

// branchEarly are the steps that end a branch wait early for any target but
// failed: a delivery that broke.
var branchEarly = []string{"FAILED", "CONFLICTED", "WITHDRAWN"}

// IsStaleOutcome tells whether state is an outcome that is not final: one a
// preset wait does not take as its answer when it held before the wait.
func IsStaleOutcome(kind, state string) bool {
	switch kind {
	case apigen.WaitSubjectKindReleaseRequest.String():
		return state == "REJECTED" || state == "CONFLICTED" || state == "FAILED"
	case apigen.WaitSubjectKindBranch.String():
		return state == "FAILED" || state == "CONFLICTED"
	}
	return false
}

// BranchPreset is what a branch wait is declared from.
type BranchPreset struct {
	// Branch is its whole name, as pushed.
	Branch string
	// Repository narrows it to one repository's delivery, by name; "" is
	// every repository that knows the branch, by their least advanced step.
	Repository string
	// ProjectSlug narrows it to one project's repositories.
	ProjectSlug string
	// Until is joined, released, live or failed.
	Until string
}

// branchTarget is what --until asks of one scope: the path its target steps
// are read at, the steps, and what wakes it early (epic qits-1676).
func branchTarget(until string, oneRepository bool) (path string, steps, early []string) {
	switch until {
	case UntilJoined:
		if oneRepository {
			return pathStep, []string{"JOINED", "MOVED"}, branchEarly
		}
		return pathEvery, []string{"JOINED", "RELEASED", "LIVE"}, branchEarly
	case UntilReleased:
		if oneRepository {
			return pathStep, []string{"RELEASED", "LIVE"}, branchEarly
		}
		return pathEvery, []string{"RELEASED", "LIVE"}, branchEarly
	case UntilLive:
		if oneRepository {
			return pathStep, []string{"LIVE"}, branchEarly
		}
		return pathEvery, []string{"LIVE"}, branchEarly
	}
	return pathStep, []string{"FAILED", "CONFLICTED"}, nil
}

// BranchDeclaration is the wait `qits wait branch` declares: one group per
// target step and one per early step, each naming the branch, and the
// repository and the project when given. The label is the CLI's; label and
// timeout are the caller's to set.
func BranchDeclaration(p BranchPreset) (Declaration, error) {
	branch := javaTrim(p.Branch)
	if branch == "" {
		return Declaration{}, badRequest("Name the branch: its whole name, like ticket/qits-123.")
	}
	if javaLen(branch) > selection.MaxValueLength {
		return Declaration{}, badRequest("The branch's name is longer than " + itoa(selection.MaxValueLength) + " characters.")
	}
	until := strings.ToLower(javaTrim(p.Until))
	if until == "" {
		until = UntilLive
	}
	if until != UntilJoined && until != UntilReleased && until != UntilLive && until != UntilFailed {
		return Declaration{}, badRequest("until must be joined, released, live or failed, not '" + bounded(p.Until, maxEcho) + "'.")
	}
	repository := javaTrim(p.Repository)
	path, steps, early := branchTarget(until, repository != "")
	common := []selection.Condition{{Path: pathBranch, Op: selection.Exact, Value: branch}}
	if repository != "" {
		common = append(common, selection.Condition{Path: pathRepo, Op: selection.Exact, Value: repository})
	}
	if p.ProjectSlug != "" {
		common = append(common, selection.Condition{Path: pathProjectSlug, Op: selection.Exact, Value: p.ProjectSlug})
	}
	var groups [][]selection.Condition
	with := func(path, value string) {
		g := append(slices.Clone(common), selection.Condition{Path: path, Op: selection.Exact, Value: value})
		groups = append(groups, g)
	}
	for _, s := range steps {
		with(path, s)
	}
	for _, s := range early {
		with(pathStep, s)
	}
	sel, err := selection.New(BranchDeliveryChanged, groups)
	if err != nil {
		return Declaration{}, badRequest("Invalid branch wait: " + err.Error())
	}
	if r := UnfollowedRefusal(sel); r != "" {
		return Declaration{}, badRequest("Invalid branch wait: " + r)
	}
	scope := " everywhere"
	if repository != "" {
		scope = " in " + repository
	}
	return Declaration{Label: ptr("branch " + branch + " " + until + scope), Selection: &sel, Preset: PresetBranch}, nil
}

var (
	qualifiedRequest = regexp.MustCompile(`(?i)^\S+-rr-\d+$`)
	wholeUUID        = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// ReleaseRequestDeclaration is the wait `qits wait release-request` declares:
// one group per outcome, on the request's qualified id as given.
func ReleaseRequestDeclaration(ref string) (Declaration, error) {
	id := javaTrim(ref)
	if !qualifiedRequest.MatchString(id) {
		return Declaration{}, badRequest("'" + bounded(id, maxEcho) + "' is neither a release request's id" +
			" (qits-ci-service-rr-12) nor a whole uuid. A wait matches it exactly, so the start of a uuid is not" +
			" enough; `qits release-request list` shows the ids.")
	}
	which := selection.Condition{Path: "releaseRequestQualifiedId", Op: selection.Exact, Value: id}
	var groups [][]selection.Condition
	for _, s := range releaseRequestOutcomes {
		groups = append(groups, []selection.Condition{which, {Path: "state", Op: selection.Exact, Value: s}})
	}
	sel, err := selection.New(ReleaseRequestStateChanged, groups)
	if err != nil {
		return Declaration{}, badRequest("Invalid release request wait: " + err.Error())
	}
	return Declaration{Label: ptr("release request " + id + " to end"), Selection: &sel, Preset: PresetReleaseRequest}, nil
}

// readableRequest is ref, or the qualified id of the release request whose
// uuid it is (qits-4928): what the events and the lists name it by. No wait is
// declared on the uuid, so without qits-release's answer there is none.
func (s *Service) readableRequest(ctx context.Context, ref string) (string, error) {
	id := strings.ToLower(javaTrim(ref))
	if !wholeUUID.MatchString(id) {
		return ref, nil
	}
	unread := func(err error) error {
		s.log().Warn("the release request of a wait could not be read by its uuid", "request", id, "error", err)
		return &Error{503, "", "Release request " + id + " cannot be read now, so nothing was done. Try again, or name it by its id," +
			" such as qits-ci-service-rr-12; `qits release-request list` shows the ids."}
	}
	if s.Resolver == nil {
		return "", unread(errors.New("no release request lookup is configured"))
	}
	ctx, cancel := context.WithTimeout(ctx, defaultWorkBudget)
	defer cancel()
	found, err := s.Resolver.Resolve(ctx, apigen.WaitSubjectKindReleaseRequest.String(), id)
	switch {
	case errors.Is(err, ErrNotFound):
		return "", notFound("Release request not found: " + id)
	case err != nil:
		return "", unread(err)
	case found == nil || !qualifiedRequest.MatchString(found.SubjectQualifiedID):
		return "", unread(errors.New("the answer names no qualified id"))
	}
	return found.SubjectQualifiedID, nil
}

// isPreset tells whether a preset declared the wait.
func isPreset(w store.AgentWait) bool { return w.Preset != nil && *w.Preset != "" }

// targetValue is the value the group of sel that matches payload asks at its
// subject's state path (state, step or everywhere); "" when no group matches
// or the group asks none.
func targetValue(sel selection.Selection, payload any) string {
	r, ok := rules[sel.Event]
	if !ok {
		return ""
	}
	g := selection.MatchedGroup(sel, payload)
	if g < 0 || g >= len(sel.When) {
		return ""
	}
	for _, c := range sel.When[g] {
		if c.Op == selection.Exact && slices.Contains(r.targetPaths, c.Path) {
			return c.Value
		}
	}
	return ""
}

// staleMatch tells whether a preset wait's match by an event from before its
// declaration (its look-back) would answer an outcome that is old news. One
// after the join the wait answers for is not (newsOfJoin).
func staleMatch(w store.AgentWait, sel selection.Selection, payload any) bool {
	if !isPreset(w) {
		return false
	}
	return IsStaleOutcome(KindOf(w.SubjectKind), targetValue(sel, payload))
}

// staleLookup tells whether a preset wait's lookup, which found its subject
// in a target state, found an outcome that is old news: a stale outcome that
// was already the recorded state before this lookup, or was found by the
// first lookup. A move from another recorded state into it is news, and so is
// one after the join the wait answers for (deliveryOfJoin).
func staleLookup(w store.AgentWait, kind string, before *string) bool {
	if !isPreset(w) || w.SubjectState == nil || !IsStaleOutcome(kind, *w.SubjectState) {
		return false
	}
	return before == nil || *before == *w.SubjectState
}

// outcomeMeaning is what an outcome a preset wait closed on means, in a
// clause; "" for a state with nothing to add.
func outcomeMeaning(kind, state string) string {
	switch kind {
	case apigen.WaitSubjectKindReleaseRequest.String():
		switch state {
		case "FINALIZED":
			return "success: released, and deployed where it deploys"
		case "REJECTED":
			return "its fold's build is red, an automation failed or an approver declined it; a push folds it again"
		case "CONFLICTED":
			return "its fold conflicted; rebase the source it names and push"
		case "FAILED":
			return "its release (tag, publish or deployment) failed; `qits release-request rerun` or a new fold re-arms it"
		}
	case apigen.WaitSubjectKindBranch.String():
		switch state {
		case "LIVE":
			return "success: deployed where it deploys, released otherwise"
		case "RELEASED":
			return "released (tagged)"
		case "JOINED", "MOVED":
			return "in a release request"
		case "FAILED":
			return "its request's fold or release failed; read the request's state to see which"
		case "CONFLICTED":
			return "its request's fold conflicted on it; rebase and push"
		case "WITHDRAWN":
			return "withdrawn from its request"
		}
	}
	return ""
}

// outcomeLine is the sentence a preset wait's turn names its outcome in.
func outcomeLine(kind, name, state, in string) string {
	line := "Outcome: " + name + " is " + bounded(state, maxValueShown)
	if in != "" {
		line += " in " + in
	}
	if m := outcomeMeaning(kind, state); m != "" {
		line += ": " + m
	}
	return line + "."
}

// withOutcome puts the outcome line after a turn's first line.
func withOutcome(turn, line string) string {
	first, rest, found := strings.Cut(turn, "\n")
	if !found {
		return turn + "\n" + line
	}
	return first + "\n" + line + "\n" + rest
}

// outcomeName is how an outcome line names the subject.
func outcomeName(w store.AgentWait, kind string, payload any) string {
	if kind == apigen.WaitSubjectKindReleaseRequest.String() {
		if obj, ok := payload.(map[string]any); ok {
			if q, ok := text(obj, "releaseRequestQualifiedId"); ok && q != "" {
				return "release request " + bounded(q, maxValueShown)
			}
		}
		return "release request " + nameOf(w, kind)
	}
	return subjectName(w, kind)
}

// namedOutcome is a preset wait's turn on its matching event, with the line
// that names its outcome. The outcome is recorded as the wait's subject state,
// so ProjectAgentWaitClosed says it too.
func (s *Service) namedOutcome(w *store.AgentWait, sel selection.Selection, payload any, turn string) string {
	kind := KindOf(w.SubjectKind)
	state := targetValue(sel, payload)
	if state == "" {
		return turn
	}
	w.SubjectState = &state
	in := ""
	if obj, ok := payload.(map[string]any); ok && kind == apigen.WaitSubjectKindBranch.String() {
		repo, _ := text(obj, pathRepo)
		qid, _ := text(obj, "qualifiedId")
		in = deliveryPlace(repo, qid)
	}
	return withOutcome(turn, outcomeLine(kind, outcomeName(*w, kind, payload), state, in))
}

// lookedUpIn is where a looked-up branch's outcome holds: the newest delivery
// in that step, as "<repository> (<request>)"; "" for any other kind.
func lookedUpIn(w store.AgentWait, r Resolved) string {
	if KindOf(w.SubjectKind) != apigen.WaitSubjectKindBranch.String() || r.Branch == nil || w.SubjectState == nil {
		return ""
	}
	in := ""
	for _, d := range BranchRows(subjectOfWait(w), r.Branch) {
		if d.Step == *w.SubjectState {
			in = deliveryPlace(d.Repository, d.QualifiedID)
		}
	}
	return in
}

func deliveryPlace(repository, request string) string {
	repository, request = bounded(repository, maxValueShown), bounded(request, maxValueShown)
	switch {
	case repository != "" && request != "":
		return repository + " (" + request + ")"
	case repository != "":
		return repository
	}
	return request
}
