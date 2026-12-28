package waits

import (
	"context"
	"slices"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Waits on the steps of a release (qits-5566). qits-release sends
// ReleaseRequestStepChanged when a step failed, and when `build and test`
// succeeded; every other state of a step is read, and the end of a build or a
// publish is ReleaseRequestPhaseEnded.

const (
	stepFailed    = "FAILED"
	stepSucceeded = "SUCCEEDED"
	// buildAndTest is the one step whose success is sent (dsl.BuildAndTestStep
	// in qits-release).
	buildAndTest = "build and test"
)

// stepIsNotSent refuses a wait on a step, and tells the holder of one that was
// open before. It fits a broken wait's reason (maxBrokenReason).
const stepIsNotSent = `ReleaseRequestStepChanged is sent only when a step failed (state=FAILED) or step="build and test" succeeded.` +
	" For the end of a phase name ReleaseRequestPhaseEnded with releaseRequestQualifiedId, phase (build, publish) and state (SUCCEEDED," +
	" FAILED). A request can fail before the phase begins: `qits wait release-request` or `qits wait branch` hears that." +
	" The steps now: `qits release-request steps`."

// stepRefusal is why a wait on steps can never match, or would hear of a
// failure alone without saying so; "" when every group names what is sent, or
// when the lookup of the step run ends the wait: a step that was run again has
// nothing else to wait for.
func stepRefusal(s selection.Selection) string {
	if s.Event != ReleaseRequestStepChanged || !s.Unconditional() && !slices.ContainsFunc(s.When, stepGroupRefused) {
		return ""
	}
	if slices.Contains(ParseSubject(&s).TargetStates, stepSucceeded) && endedByLookup(s) {
		return ""
	}
	return stepIsNotSent
}

func stepGroupRefused(group []selection.Condition) bool {
	var state, step []selection.Condition
	named := false
	for _, c := range group {
		switch c.Path {
		case "state":
			state = append(state, c)
		case pathStep:
			step = append(step, c)
			named = named || c.Op == selection.Exact || c.Op == selection.Prefix
		}
		if c.Op == selection.Absent && (c.Path == "state" || c.Path == pathStep) {
			return true // every event has both
		}
	}
	failure := selection.GroupMatches(state, map[string]any{"state": stepFailed})
	success := selection.GroupMatches(state, map[string]any{"state": stepSucceeded})
	if !success {
		return !failure
	}
	return !named || !selection.GroupMatches(step, map[string]any{pathStep: buildAndTest})
}

// endedByLookup tells whether the lookup of a step run by its id ends the
// wait, however the step ends: it finds the state waited for, or one that
// breaks the wait. FAILED is left out, for that is sent.
func endedByLookup(s selection.Selection) bool {
	subject := ParseSubject(&s)
	if subject.Kind != apigen.WaitSubjectKindCiRun.String() {
		return false
	}
	for _, end := range []string{stepSucceeded, "SKIPPED", "SUPERSEDED", "OWED"} {
		if slices.Contains(subject.TargetStates, end) && !stateMeets(&s, end) {
			return false
		}
	}
	return true
}

// closeStepWaits closes the OPEN waits that a version before qits-5566 took
// and that would now run into their timeout, with what to name instead. Every
// sweep runs it: while a new version replaces the old one, that still takes
// them.
func (s *Service) closeStepWaits(ctx context.Context) {
	if !s.Selects(ctx, ReleaseRequestStepChanged) {
		return
	}
	c := &closing{}
	err := s.tx(ctx, func(q *store.Queries) error {
		open, err := q.LockOpenWaitsByEvent(ctx, ReleaseRequestStepChanged)
		if err != nil {
			return err
		}
		for _, w := range open {
			sel, _ := storedSelection(w.Selection)
			if sel == nil || endedByLookup(*sel) {
				continue
			}
			if r := stepRefusal(*sel); r != "" {
				if err := s.closeBroken(ctx, q, &w, Broken{WhyNotSent, r}, c); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		s.log().Warn("the waits on steps that are sent no more were not closed; the next pass tries again", "error", err)
		return
	}
	if c.closed > 0 {
		s.afterMatched(ctx, c)
	}
}
