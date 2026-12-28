package waits

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

// qits-5566: of a step, qits-release sends a failure, and the success of `build and test`.

const stepRequest = "releaseRequestQualifiedId"

func TestAWaitOnAStepNamesWhatIsSent(t *testing.T) {
	of, run := exact(stepRequest, "x-rr-1"), exact("stepRunId", "7")
	failed, succeeded := exact("state", "FAILED"), exact("state", "SUCCEEDED")
	tested, image := exact("step", "build and test"), exact("step", "build image")
	for name, c := range map[string]struct {
		group   []selection.Condition
		refused bool
	}{
		"a step run's failure":                     {group(run, failed), false},
		"any failure of a request":                 {group(of, failed), false},
		"another step's failure":                   {group(of, image, failed), false},
		"any failure":                              {group(failed), false},
		"a failure by prefix":                      {group(of, cPre("state", "FAIL")), false},
		"a failure with a step":                    {group(of, failed, cHas("step")), false},
		"build and test, both ends":                {group(of, tested), false},
		"build and test, its state present":        {group(of, tested, cHas("state")), false},
		"build and test, succeeded":                {group(of, tested, succeeded), false},
		"build and test, failed":                   {group(of, tested, failed), false},
		"build and test of a step run":             {group(run, tested, succeeded), false},
		"build and test by prefix":                 {group(of, cPre("step", "build and"), succeeded), false},
		"build and test, succeeded by prefix":      {group(of, tested, cPre("state", "S")), false},
		"another step's success":                   {group(of, image, succeeded), true},
		"another step by prefix":                   {group(of, cPre("step", "push"), succeeded), true},
		"another step, both ends":                  {group(of, image), true},
		"a step run's success, looked up":          {group(run, succeeded), false},
		"a step run's success, and its phase":      {group(run, exact("phase", "build"), succeeded), true},
		"a step run":                               {group(run), true},
		"a request":                                {group(of), true},
		"a request, a state present":               {group(of, cHas("state")), true},
		"a request's success":                      {group(of, succeeded), true},
		"a request's success, a step present":      {group(of, cHas("step"), succeeded), true},
		"a phase's success":                        {group(of, exact("phase", "build"), succeeded), true},
		"no state":                                 {group(of, tested, cNo("state")), true},
		"no step":                                  {group(of, cNo("step"), failed), true},
		"two states at once":                       {group(of, tested, failed, succeeded), true},
		"two steps at once":                        {group(of, tested, image, succeeded), true},
		"build and test running":                   {group(of, tested, exact("state", "RUNNING")), true},
		"a state nobody has":                       {group(of, exact("state", "SUCCESS")), true},
		"a prefix of states that are sent no more": {group(of, cPre("state", "SK")), true},
	} {
		t.Run(name, func(t *testing.T) {
			s := sel(t, ReleaseRequestStepChanged, c.group)
			want := ""
			if c.refused {
				want = stepIsNotSent
			}
			eq(t, UnfollowedRefusal(*s), want)
			// A group is judged by itself: a good one beside it changes nothing.
			eq(t, UnfollowedRefusal(*sel(t, ReleaseRequestStepChanged, group(run, failed), c.group)), want)
		})
	}
	eq(t, UnfollowedRefusal(*sel(t, ReleaseRequestStepChanged)), stepIsNotSent, "every step")
	for _, state := range []string{"QUEUED", "LEASED", "STARTING", "RUNNING", "ENDING", "SKIPPED", "SUPERSEDED", "OWED"} {
		eq(t, UnfollowedRefusal(*sel(t, ReleaseRequestStepChanged, group(run, exact("state", state)))), stepIsNotSent, state)
	}
}

func TestTheRefusalOfAStepSaysWhatToName(t *testing.T) {
	for _, part := range []string{"state=FAILED", `step="build and test"`, "ReleaseRequestPhaseEnded", stepRequest, "phase (build, publish)", "state (SUCCEEDED, FAILED)",
		"qits wait release-request", "qits wait branch", "qits release-request steps"} {
		has(t, stepIsNotSent, part)
	}
	if n := javaLen(stepIsNotSent); n > maxBrokenReason {
		t.Errorf("%d characters do not fit a broken wait's reason", n)
	}
}

// The door refuses it whatever recent events carry, and says a wrong field first.
func TestTheDoorRefusesAStepThatIsNotSent(t *testing.T) {
	e := newEnv(t)
	e.s.Settings.FieldWitnessWindow = 7 * 24 * time.Hour
	e.recent.add("e-1", ReleaseRequestStepChanged, time.Now().Add(-time.Minute), `{"stepRunId":7,"state":"SUCCEEDED","freshField":"y"}`)
	declare := func(when string) error {
		_, err := e.s.declaration(e.ctx(), createBody{Selection: fmt.Appendf(nil, `{"event":"ReleaseRequestStepChanged","when":[[%s]]}`, when)})
		return err
	}
	const run, fresh = `{"path":"stepRunId","op":"exact","value":"7"}`, `,{"path":"freshField","op":"exists"}`
	for _, when := range []string{run, run + `,{"path":"state","op":"exact","value":"SUCCEEDED"}` + fresh, run + fresh} {
		err := declare(when)
		eq(t, status(err), http.StatusBadRequest)
		eq(t, err.Error(), "Invalid selection: "+stepIsNotSent)
	}
	contains(t, declare(run+`,{"path":"stat","op":"exact","value":"SUCCEEDED"}`).Error(), "did you mean 'state'?")
	for _, when := range []string{run + fresh + `,{"path":"state","op":"exact","value":"FAILED"}`, run + `,{"path":"state","op":"exact","value":"SUCCEEDED"}`} {
		if err := declare(when); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheEndOfAPhaseCanBeWaitedFor(t *testing.T) {
	const event = "ReleaseRequestPhaseEnded"
	cAdmitted(t, event, exact(stepRequest, "x-rr-1"), exact("phase", "build"), exact("state", "SUCCEEDED"))
	cAdmitted(t, event, exact("repoName", "r"), exact("projectSlug", "qits"), exact("worktreeKind", "RELEASE"), cHas("worktreeId"),
		cHas("generation"), cHas("sha"), cHas("changedAt"))
	has(t, cRefused(t, event, exact("step", "build and test")), "carries no field 'step'")

	e := newEnv(t)
	w := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("the build", sel(t, event,
		group(exact(stepRequest, "x-rr-1"), exact("phase", "build"), exact("state", "SUCCEEDED")),
		group(exact(stepRequest, "x-rr-1"), exact("phase", "build"), exact("state", "FAILED"))), nil), ""))(t)
	// The payload as qits-release's golden master has it.
	eq(t, must(e.s.OnEvent(e.ctx(), "p-1", event, nil, `{"changedAt":"2026-01-01T00:00:00Z","generation":1,"phase":"build",
		"projectSlug":"contract","releaseRequestQualifiedId":"x-rr-1","repoName":"r","sha":"01","state":"FAILED","worktreeId":33,"worktreeKind":"FOLD"}`))(t), 1)
	p := payloadOf[deskWaitClosed](t, e.bus.of(NameDeskWaitClosed, w.ID)[0].Payload)
	eq(t, p.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(p.SubjectKind), apigen.WaitSubjectKindReleaseRequest.String(), "the desk's close names the request, as for its steps")
	eq(t, deref(p.SubjectRef), "x-rr-1")
}

// --- waits that were open before (qits-5566) ---

func TestAnOpenWaitOnAStepThatIsSentNoMoreIsClosedWithWhatToName(t *testing.T) {
	e := newEnv(t)
	of1 := exact(stepRequest, "x-rr-1")
	ends := sel(t, ReleaseRequestStepChanged, group(of1, exact("step", "build image"), exact("state", "SUCCEEDED")),
		group(of1, exact("step", "build image"), exact("state", "FAILED")))
	agent := e.agent("w-steps")
	agents := must(e.s.Create(e.ctx(), agent, decl("the image", ends, nil)))(t)
	desks := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("the image", ends, nil), ""))(t)
	projects := must(e.paCreate(uuid.New(), item{uuid.New(), "qits-2573"}, decl("the image", ends, nil)))(t)
	kicks := e.agents.kicked()

	restarted := e.service()
	restarted.Sweep(e.ctx())
	turn := "Wait closed, it cannot be met any more: " + stepIsNotSent + ` Your label: "the image"`
	for _, id := range []uuid.UUID{agents.ID, desks.ID, projects.ID} {
		w := e.wait(id)
		eq(t, w.State, apigen.AgentWaitStateBroken.String())
		eq(t, deref(w.BrokenReason), stepIsNotSent)
	}
	eq(t, e.pending(agent), turn)
	eq(t, e.agents.kicked(), kicks+1)
	eq(t, deref(e.wait(desks.ID).ClosedTurn), turn)
	eq(t, len(e.bus.of(NameAgentWaitClosed, agents.ID)), 1)
	eq(t, len(e.bus.of(NameDeskWaitClosed, desks.ID)), 1)
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, projects.ID)), 1)

	restarted.Sweep(e.ctx())
	eq(t, strings.Count(e.pending(agent), "Wait closed"), 1, "once")
}

func TestAnOpenWaitThatCanStillEndStaysOpen(t *testing.T) {
	run, succeeded, failed := exact("stepRunId", "7"), exact("state", "SUCCEEDED"), exact("state", "FAILED")
	for name, c := range map[string]struct {
		when [][]selection.Condition
		open bool
	}{
		"a failure":                       {[][]selection.Condition{{exact(stepRequest, "x-rr-1"), failed}}, true},
		"build and test":                  {[][]selection.Condition{{exact(stepRequest, "x-rr-1"), exact("step", "build and test"), succeeded}}, true},
		"a step run, looked up":           {[][]selection.Condition{{run, succeeded}, {run, failed}}, true},
		"a step run alone, looked up":     {[][]selection.Condition{{run}}, true},
		"a step run that runs, looked up": {[][]selection.Condition{{run, exact("state", "RUNNING")}}, true},
		// The lookup says a state and no phase, so it can neither meet nor break this one.
		"a step run with more than its state": {[][]selection.Condition{{run, exact("phase", "build"), succeeded}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			w := must(e.s.Create(e.ctx(), e.agent("w-open"), decl("look", sel(t, ReleaseRequestStepChanged, c.when...), nil)))(t)
			e.s.Sweep(e.ctx())
			want := apigen.AgentWaitStateBroken.String()
			if c.open {
				want = apigen.AgentWaitStateOpen.String()
			}
			eq(t, e.wait(w.ID).State, want)
		})
	}
}

// No event tells the success of a step run any more; its lookup, every RecheckEvery, does.
func TestAStoredWaitOnAStepRunsSuccessEndsByItsLookup(t *testing.T) {
	for name, c := range map[string]struct {
		when  [][]selection.Condition
		state string
	}{
		"its ends":  {runEnds(t, "7").When, apigen.AgentWaitStateMatched.String()},
		"no state":  {[][]selection.Condition{{exact("stepRunId", "7")}}, apigen.AgentWaitStateBroken.String()},
		"a failure": {[][]selection.Condition{{exact("stepRunId", "7"), exact("state", "FAILED")}}, apigen.AgentWaitStateBroken.String()},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.resolver.answer("7", Resolved{SubjectID: "7", State: "RUNNING", StateAt: tp(time.Now())})
			w := must(e.s.Create(e.ctx(), e.agent("w-run"), decl("run", sel(t, ReleaseRequestStepChanged, c.when...), nil)))(t)
			eq(t, w.State, apigen.AgentWaitStateOpen.String())
			e.resolver.answer("7", Resolved{SubjectID: "7", State: "SUCCEEDED", StateAt: tp(time.Now())})
			later := time.Now().Add(RecheckEvery + time.Minute)
			e.s.Now = func() time.Time { return later }
			e.s.Sweep(e.ctx())
			e.s.ResolveUnresolved(e.ctx())
			eq(t, e.wait(w.ID).State, c.state)
		})
	}
}

// What the service declares itself names no step, so none of it is refused.
func TestThePresetsNameNoStep(t *testing.T) {
	for _, d := range []Declaration{rrPreset(t), must(MembershipDeclaration("ticket/qits-1", "r", "qits"))(t), ThreadDeclaration("t-1", presetRR),
		must(BranchDeclaration(BranchPreset{Branch: "ticket/qits-1", Until: UntilLive}))(t)} {
		if r := UnfollowedRefusal(*d.Selection); r != "" || d.Selection.Event == ReleaseRequestStepChanged {
			t.Errorf("%s: %s", *d.Label, r)
		}
	}
}
