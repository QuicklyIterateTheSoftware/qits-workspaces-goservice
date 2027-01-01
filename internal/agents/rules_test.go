package agents

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ported from Java ProvisionFailuresTest, AgentSlotsTest, AgentPhasesTest
// and AgentAttentionTest: the pure rules.

func TestProvisionFailures(t *testing.T) {
	if failureCause(ptr("Workspace ws-1a2b did not finish provisioning within 600s")) !=
		failureCause(ptr("Workspace ws-9f did not finish provisioning within 900s")) {
		t.Error("ids and numbers make a different cause")
	}
	if c := failureCause(ptr("lease 01a2335a-a452-745c-a451-072e7de330ed failed")); c != "lease <id> failed" {
		t.Errorf("cause %q", c)
	}
	if failureCause(nil) != "it failed to start" || failureCause(ptr("  ")) != "it failed to start" {
		t.Error("no error is 'it failed to start'")
	}
	if nextFailure(0, nil, "a") != 1 || nextFailure(2, ptr("a"), "a") != 3 || nextFailure(2, ptr("a"), "b") != 1 {
		t.Error("counting")
	}
	for _, c := range []struct {
		before *string
		same   bool
		slot   int64
		want   string
	}{{nil, false, 7, "7"}, {ptr("5"), true, 7, "5,7"}, {ptr("5"), false, 7, "7"},
		{ptr("5,7,7"), false, 7, "7,7,7"}, {ptr("7,5"), false, 7, "7"},
		{ptr("1,2,3,4,5,6,7,8,9,10"), true, 11, "2,3,4,5,6,7,8,9,10,11"}} {
		if got := failureSlots(c.before, c.same, c.slot); got != c.want {
			t.Errorf("slots %v %v %d = %q", c.before, c.same, c.slot, got)
		}
	}
	if describeSlots("5,7", 9) != "workspace 5, workspace 7" || describeSlots("5,7", 1) != "workspace 7" {
		t.Error("describeSlots")
	}
	for e, want := range map[string]bool{
		"Workspace ws-1abc did not finish provisioning within 600s":                           false,
		"git clone exited 128 (http://h/git/p/w)":                                             false,
		"the existing checkout at /workspace is not a usable checkout: it has no HEAD commit": true,
		"could not align the existing checkout with its project-scoped origin":                true,
		"fatal: loose object abc is CORRUPT":                                                  true,
		"fatal: not a git repository: /workspace/.git":                                        true,
	} {
		if discardsVolume(ptr(e)) != want {
			t.Errorf("discardsVolume(%q) != %v", e, want)
		}
	}
	if discardsVolume(nil) {
		t.Error("no error discards the volume")
	}
	if n, ok := lastSlot(ptr("5,7")); !ok || n != 7 {
		t.Error("lastSlot 5,7")
	}
	if n, ok := lastSlot(ptr("7")); !ok || n != 7 {
		t.Error("lastSlot 7")
	}
	if _, ok := lastSlot(nil); ok {
		t.Error("lastSlot nil")
	}
	if _, ok := lastSlot(ptr("x")); ok {
		t.Error("lastSlot x")
	}
}

func TestSlots(t *testing.T) {
	ws := func(runtime string, adhocLease bool) *store.Workspace {
		w := &store.Workspace{ID: 1, RuntimeStatus: runtime}
		if adhocLease {
			w.Adhoc, w.LeaseID = true, ptr(uuid.New())
		}
		return w
	}
	agent := func(run string, placed bool) store.AgentWorktree {
		a := store.AgentWorktree{State: apigen.AgentStateActive.String(), RunState: run}
		if placed {
			a.WorkspaceID = ptr(int64(1))
		}
		return a
	}
	onNodes := func(container bool) *store.Workspace {
		w := ws(apigen.WorkspaceRuntimeStatusRunning.String(), false)
		w.Home, w.Node = ptr(apigen.WorkspaceHomeNodes.String()), ptr("node-1")
		if container {
			w.ContainerID = ptr(uuid.New())
		}
		return w
	}
	cases := []struct {
		name string
		a    store.AgentWorktree
		w    *store.Workspace
		want string
	}{
		{"no workspace yet, queued", agent(apigen.AgentRunStateQueued.String(), false), nil, apigen.AgentSlotQueued.String()},
		{"no workspace, not queued", agent(apigen.AgentRunStateStopped.String(), false), nil, apigen.AgentSlotNone.String()},
		{"placed in a queued workspace", agent(apigen.AgentRunStateRunning.String(), true), ws(apigen.WorkspaceRuntimeStatusQueued.String(), true), apigen.AgentSlotQueued.String()},
		{"a target workspace holding its lease", agent(apigen.AgentRunStateRunning.String(), true), ws(apigen.WorkspaceRuntimeStatusRunning.String(), true), apigen.AgentSlotHeld.String()},
		{"a failed workspace", agent(apigen.AgentRunStateRunning.String(), true), ws(apigen.WorkspaceRuntimeStatusFailed.String(), true), apigen.AgentSlotNone.String()},
		{"stopped with no lease", agent(apigen.AgentRunStateRunning.String(), true), ws(apigen.WorkspaceRuntimeStatusStopped.String(), false), apigen.AgentSlotNone.String()},
		{"on nodes with a container", agent(apigen.AgentRunStateRunning.String(), true), onNodes(true), apigen.AgentSlotHeld.String()},
		{"on nodes, container given up", agent(apigen.AgentRunStateRunning.String(), true), onNodes(false), apigen.AgentSlotNone.String()},
		{"gone", agent(apigen.AgentRunStateRunning.String(), true), nil, apigen.AgentSlotNone.String()},
	}
	for _, c := range cases {
		if got := slotOf(c.a, c.w); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	removed := agent(apigen.AgentRunStateRunning.String(), true)
	removed.State = apigen.AgentStateRemoved.String()
	if slotOf(removed, ws(apigen.WorkspaceRuntimeStatusRunning.String(), true)) != apigen.AgentSlotNone.String() {
		t.Error("a removed agent holds none")
	}
}

func TestPhases(t *testing.T) {
	created := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	placed, queued, started := created.Add(time.Minute), created.Add(2*time.Minute), created.Add(3*time.Minute)
	running := func() store.AgentWorktree {
		return store.AgentWorktree{State: apigen.AgentStateActive.String(), RunState: apigen.AgentRunStateRunning.String(), CreatedAt: created,
			WorkspaceID: ptr(int64(1)), PlacedAt: &placed}
	}
	slot := func(runtime string, err *string) *store.Workspace {
		return &store.Workspace{ID: 1, RuntimeStatus: runtime, RuntimeError: err, QueuedAt: &queued}
	}
	is := func(name string, r phaseReading, phase string, since *time.Time, detail *string) {
		t.Helper()
		if deref(r.phase) != phase || !sameTime(r.since, since) || !sameString(r.detail, detail) {
			t.Errorf("%s: %v %v %v", name, deref(r.phase), r.since, deref(r.detail))
		}
	}
	for _, run := range []string{apigen.AgentRunStateRunning.String(), apigen.AgentRunStateQueued.String(), apigen.AgentRunStateStopped.String()} {
		a := running()
		a.State, a.RunState = apigen.AgentStateRemoved.String(), run
		if phaseOf(a, nil, true, true, nil).phase != nil {
			t.Errorf("a removed %s agent has a phase", run)
		}
	}
	obsolete := running()
	obsolete.State, obsolete.StartedAt = apigen.AgentStateObsolete.String(), &started
	is("obsolete still has its phase", phaseOf(obsolete, slot(apigen.WorkspaceRuntimeStatusRunning.String(), nil), true, false, nil), apigen.AgentPhaseReady.String(), &started, nil)

	q := running()
	q.RunState, q.WorkspaceID, q.QueuedAt = apigen.AgentRunStateQueued.String(), nil, &queued
	is("queued since it was queued", phaseOf(q, nil, false, false, nil), apigen.AgentPhaseQueued.String(), &queued, nil)
	q.QueuedAt = nil
	is("a queued agent with no slot carries no detail", phaseOf(q, nil, false, false, nil), apigen.AgentPhaseQueued.String(), &created, nil)

	is("on a queued slot since the slot was", phaseOf(running(), slot(apigen.WorkspaceRuntimeStatusQueued.String(), nil), false, false, nil), apigen.AgentPhaseQueued.String(), &queued, nil)
	noQueued := slot(apigen.WorkspaceRuntimeStatusQueued.String(), ptr("waiting for a target"))
	noQueued.QueuedAt = nil
	is("on a queued slot with no queued time", phaseOf(running(), noQueued, false, false, nil), apigen.AgentPhaseQueued.String(), &placed, ptr("waiting for a target"))
	is("a blank slot error is no detail", phaseOf(running(), slot(apigen.WorkspaceRuntimeStatusQueued.String(), ptr("  ")), false, false, nil), apigen.AgentPhaseQueued.String(), &queued, nil)

	is("slot gone", phaseOf(running(), nil, false, false, nil), apigen.AgentPhaseProvisioning.String(), &placed, nil)
	is("daemon not connected", phaseOf(running(), slot(apigen.WorkspaceRuntimeStatusRunning.String(), nil), false, false, nil), apigen.AgentPhaseProvisioning.String(), &placed, nil)
	stopped := slot(apigen.WorkspaceRuntimeStatusStopped.String(), ptr("no space available"))
	is("a start of its stopped workspace waits", phaseOf(running(), stopped, false, false, nil), apigen.AgentPhaseProvisioning.String(), &placed, ptr("no space available"))
	stopped.QueuedAt = nil
	is("the workspace is started for its first start", phaseOf(running(), stopped, false, false, nil), apigen.AgentPhaseProvisioning.String(), &placed, ptr("no space available"))
	ran := running()
	ran.StartedWorkspaceID, ran.CommandID = ptr(int64(1)), ptr("cmd-1")
	if r := phaseOf(ran, stopped, false, false, nil); r.phase != nil {
		t.Errorf("an agent whose workspace stopped under it has a phase: %v", deref(r.phase))
	}
	turn := running()
	turn.PendingText = ptr("your answer")
	is("a turn starts the stopped workspace", phaseOf(turn, slot(apigen.WorkspaceRuntimeStatusStopped.String(), nil), false, false, nil), apigen.AgentPhaseProvisioning.String(), &placed, nil)
	is("provisioning carries the error", phaseOf(running(), slot(apigen.WorkspaceRuntimeStatusProvisioning.String(), ptr("pulling")), false, false, nil),
		apigen.AgentPhaseProvisioning.String(), &placed, ptr("pulling"))

	is("placed, not started", phaseOf(running(), slot(apigen.WorkspaceRuntimeStatusRunning.String(), ptr("x")), true, false, nil), apigen.AgentPhaseStarting.String(), &placed, nil)
	s := running()
	s.StartedAt = &started
	is("started", phaseOf(s, slot(apigen.WorkspaceRuntimeStatusRunning.String(), ptr("x")), true, false, nil), apigen.AgentPhaseReady.String(), &started, nil)

	legacy := running()
	legacy.PlacedAt = nil
	is("legacy, started here", phaseOf(legacy, slot(apigen.WorkspaceRuntimeStatusRunning.String(), nil), true, true, nil), apigen.AgentPhaseReady.String(), nil, nil)
	is("legacy, with activity", phaseOf(legacy, slot(apigen.WorkspaceRuntimeStatusRunning.String(), nil), true, false, ptr("BUSY")), apigen.AgentPhaseReady.String(), nil, nil)
	is("legacy, silent", phaseOf(legacy, slot(apigen.WorkspaceRuntimeStatusRunning.String(), nil), true, false, nil), apigen.AgentPhaseStarting.String(), nil, nil)
	legacy.StartedAt = &started
	is("legacy, with a start time", phaseOf(legacy, slot(apigen.WorkspaceRuntimeStatusRunning.String(), nil), true, false, nil), apigen.AgentPhaseReady.String(), &started, nil)
}

var (
	attNow    = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	attConfig = attentionConfig{idleAfter: 30 * time.Minute, blockedAfter: 30 * time.Minute, requestOverdueAfter: 3 * time.Hour}
)

const ends = `["FINALIZED","REJECTED","FAILED","WITHDRAWN","OBSOLETE"]`

func attAgent() store.AgentWorktree {
	return store.AgentWorktree{ID: uuid.New(), State: apigen.AgentStateActive.String(), RunState: apigen.AgentRunStateRunning.String(),
		EntityStatus: ptr("IMPLEMENTING"), EntityBlocked: ptr(false)}
}

func attIdle(minutes int) store.AgentWorktree {
	a := attAgent()
	a.WaitingSince = ptr(attNow.Add(-time.Duration(minutes) * time.Minute))
	return a
}

func attBlocked(source string, minutes int) store.AgentWorktree {
	a := attAgent()
	a.EntityBlocked, a.BlockSource, a.BlockAuthor = ptr(true), &source, ptr("anna")
	a.BlockedAt = ptr(attNow.Add(-time.Duration(minutes) * time.Minute))
	return a
}

func attWait(kind string, ref *string, targets string, state *string, stateAt *time.Time) store.AgentWait {
	return store.AgentWait{ID: uuid.New(), AgentID: ptr(uuid.New()), Label: "a wait", State: "OPEN",
		CreatedAt: attNow.Add(-5 * time.Hour), SubjectKind: &kind, SubjectRef: ref, TargetStates: &targets,
		SubjectState: state, SubjectStateAt: stateAt}
}

func judge(a store.AgentWorktree, waits ...store.AgentWait) *attention {
	return evaluateAttention(a, waits, nil, attNow, attConfig)
}

func code(at *attention) string {
	if at == nil {
		return ""
	}
	return at.code
}

func TestAttentionWaitSubjectPassed(t *testing.T) {
	at := ptr(time.Date(2026, 10, 28, 10, 42, 0, 0, time.UTC))
	for _, c := range []struct {
		kind, state, targets string
		passed               bool
	}{
		{"RELEASE_REQUEST", "FINALIZED", `[]`, false},
		{"RELEASE_REQUEST", "FINALIZED", `["FINALIZED"]`, true},
		{"RELEASE_REQUEST", "WITHDRAWN", `["FINALIZED"]`, false},
		{"RELEASE_REQUEST", "PENDING", `["FINALIZED"]`, false},
		{"RELEASE_REQUEST", "PENDING", `["PENDING"]`, true},
		{"CI_RUN", "SUCCESS", `[]`, false},
		{"CI_RUN", "SUCCESS", `["SUCCESS","FAILED"]`, true},
		{"CI_RUN", "RUNNING", `["SUCCESS","FAILED"]`, false},
		{"CI_RUN", "CANCELLED", `["SUCCESS","FAILED"]`, false},
		{"WORK_ITEM", "VERIFIED", `["VERIFIED"]`, true},
		{"WORK_ITEM", "VERIFYING", `["VERIFIED"]`, false},
		{"WORK_ITEM", "DROPPED", `["VERIFIED"]`, false},
		{"COMMENTS", "x", `[]`, false},
		{"OTHER", "DONE", `[]`, false},
	} {
		w := attWait(c.kind, ptr("ref-1"), c.targets, &c.state, at)
		got := judge(attAgent(), w)
		if !c.passed {
			if got != nil {
				t.Errorf("%s %s in %s: %+v", c.kind, c.state, c.targets, got)
			}
			continue
		}
		if code(got) != apigen.AttentionCodeWaitSubjectPassed.String() || *got.waitID != w.ID || !got.since.Equal(*at) {
			t.Errorf("%s %s in %s: %+v", c.kind, c.state, c.targets, got)
		}
	}
	stateAt := ptr(time.Date(2026, 10, 28, 10, 42, 31, 0, time.UTC))
	rr := attWait("RELEASE_REQUEST", ptr("rr-uuid"), ends, ptr("FINALIZED"), stateAt)
	rr.SubjectQualifiedID = ptr("qits-projects-service-rr-368")
	item := attWait("WORK_ITEM", ptr("item-uuid"), `["VERIFIED"]`, ptr("VERIFIED"), stateAt)
	run := attWait("CI_RUN", ptr("108974"), `["SUCCEEDED","FAILED"]`, ptr("FAILED"), stateAt)
	for w, want := range map[*store.AgentWait]string{
		&rr:   "Waits on qits-projects-service-rr-368 to end; it is FINALIZED since 10:42",
		&item: "Waits on item-uuid to be VERIFIED; it is VERIFIED since 10:42",
		&run:  "Waits on step run 108974 to end; it is FAILED since 10:42",
	} {
		if got := judge(attAgent(), *w); got == nil || got.reason != want {
			t.Errorf("reason %+v, want %q", got, want)
		}
	}
}

func TestAttentionBlockedNoDesk(t *testing.T) {
	for _, c := range []struct {
		source  string
		minutes int
		needs   bool
	}{{"EXPLICIT", 50, true}, {"BOTH", 50, true}, {"explicit", 30, true}, {"EXPLICIT", 29, false}, {"AGENT_WAITING", 50, false}, {"UNMET_NEEDS", 50, false}, {"unmet_needs", 50, false}} {
		got := judge(attBlocked(c.source, c.minutes))
		if !c.needs {
			if got != nil {
				t.Errorf("%s %d: %+v", c.source, c.minutes, got)
			}
			continue
		}
		if code(got) != apigen.AttentionCodeBlockedNoDesk.String() || !got.since.Equal(attNow.Add(-time.Duration(c.minutes)*time.Minute)) || got.waitID != nil {
			t.Errorf("%s %d: %+v", c.source, c.minutes, got)
		}
	}
	before := attBlocked("EXPLICIT", 50)
	before.DeskAskedAt = ptr(before.BlockedAt.Add(-time.Minute))
	after := attBlocked("EXPLICIT", 50)
	after.DeskAskedAt = ptr(after.BlockedAt.Add(time.Minute))
	atOnce := attBlocked("EXPLICIT", 50)
	atOnce.DeskAskedAt = atOnce.BlockedAt
	if code(judge(before)) != apigen.AttentionCodeBlockedNoDesk.String() || judge(after) != nil || judge(atOnce) != nil {
		t.Error("a desk comment after the block began ends it, one before does not")
	}
	if r := judge(attBlocked("EXPLICIT", 50)).reason; r != "Blocked 50 min by anna, no @desk comment since" {
		t.Errorf("reason %q", r)
	}
	nobody := attBlocked("BOTH", 125)
	nobody.BlockAuthor = nil
	if r := judge(nobody).reason; r != "Blocked 2 h 5 min, no @desk comment since" {
		t.Errorf("reason %q", r)
	}
	untimed := attBlocked("EXPLICIT", 50)
	untimed.BlockedAt = nil
	if judge(untimed) != nil {
		t.Error("a block with no recorded start is timed")
	}
}

func TestAttentionIdleNoWait(t *testing.T) {
	got := judge(attIdle(42))
	if code(got) != apigen.AttentionCodeIdleNoWait.String() || got.reason != "Idle 42 min with no wait and no block" ||
		!got.since.Equal(attNow.Add(-42*time.Minute)) || got.waitID != nil {
		t.Fatalf("%+v", got)
	}
	if code(judge(attIdle(30))) != apigen.AttentionCodeIdleNoWait.String() || judge(attIdle(29)) != nil {
		t.Error("the threshold")
	}
	for _, s := range []string{"REFINED", "READY_FOR_DEV", "IMPLEMENTED", "implemented", "VERIFIED", "DONE", "DROPPED", "verified"} {
		a := attIdle(90)
		a.EntityStatus = &s
		if judge(a) != nil {
			t.Errorf("%s is idle", s)
		}
	}
	closedBlocked := attBlocked("EXPLICIT", 50)
	closedBlocked.EntityStatus = ptr("VERIFIED")
	closed := attAgent()
	closed.EntityStatus = ptr("VERIFIED")
	passed := attWait("WORK_ITEM", ptr("item-uuid"), `["VERIFIED"]`, ptr("VERIFIED"), ptr(attNow.Add(-time.Minute)))
	if code(judge(closedBlocked)) != apigen.AttentionCodeBlockedNoDesk.String() || code(judge(closed, passed)) != apigen.AttentionCodeWaitSubjectPassed.String() {
		t.Error("a closed item still gets the other rules")
	}
	pending := attIdle(90)
	pending.PendingText = ptr("You ended your turn with no open wait")
	stopped := attIdle(90)
	stopped.RunState = apigen.AgentRunStateStopped.String()
	noSource := attIdle(90)
	noSource.EntityBlocked = ptr(true)
	for name, a := range map[string]store.AgentWorktree{"pending": pending, "stopped": stopped,
		"working": attAgent(), "a block with no source": noSource} {
		if judge(a) != nil {
			t.Errorf("%s needs attention", name)
		}
	}
	if judge(attIdle(90), attWait("OTHER", nil, "[]", nil, nil)) != nil {
		t.Error("an open wait excuses idleness")
	}
	for _, src := range []string{"AGENT_WAITING", "UNMET_NEEDS"} {
		derived := attIdle(90)
		derived.EntityBlocked, derived.BlockSource = ptr(true), ptr(src)
		if code(judge(derived)) != apigen.AttentionCodeIdleNoWait.String() {
			t.Errorf("blockSource %s should not exempt from IDLE_NO_WAIT", src)
		}
	}
	for _, s := range []string{apigen.AgentStateObsolete.String(), apigen.AgentStateRemoved.String()} {
		a := attIdle(90)
		a.State = s
		if judge(a) != nil {
			t.Errorf("%s needs attention", s)
		}
	}
}

func TestAttentionWaitOverdue(t *testing.T) {
	run := attWait("CI_RUN", ptr("108974123"), `["SUCCESS"]`, ptr("RUNNING"), ptr(attNow.Add(-100*time.Minute)))
	run.SubjectExpectedBy = ptr(attNow.Add(-65 * time.Minute))
	got := judge(attAgent(), run)
	if code(got) != apigen.AttentionCodeWaitOverdue.String() || *got.waitID != run.ID || !got.since.Equal(*run.SubjectExpectedBy) ||
		got.reason != "Step run 108974123 RUNNING for 1 h 40 min, expected about 35 min" {
		t.Errorf("%+v", got)
	}
	queued := attWait("CI_RUN", ptr("108975"), `[]`, ptr("QUEUED"), ptr(attNow.Add(-130*time.Minute)))
	queued.SubjectExpectedBy = ptr(time.Date(2026, 10, 28, 11, 50, 0, 0, time.UTC))
	if r := judge(attAgent(), queued).reason; r != "Step run 108975 QUEUED for 2 h 10 min, past its expected finish at 11:50" {
		t.Errorf("reason %q", r)
	}
	notYet := attWait("CI_RUN", ptr("r"), `[]`, ptr("RUNNING"), ptr(attNow.Add(-5*time.Minute)))
	notYet.SubjectExpectedBy = ptr(attNow.Add(time.Minute))
	unpredicted := attWait("CI_RUN", ptr("r"), `[]`, ptr("RUNNING"), ptr(attNow.Add(-9*time.Hour)))
	if judge(attAgent(), notYet) != nil || judge(attAgent(), unpredicted) != nil {
		t.Error("a run not past its expected finish is overdue")
	}
	rr := attWait("RELEASE_REQUEST", ptr("rr-uuid"), ends, ptr("PENDING"), ptr(attNow.Add(-190*time.Minute)))
	rr.SubjectQualifiedID = ptr("qits-qits-rr-12")
	got = judge(attAgent(), rr)
	if code(got) != apigen.AttentionCodeWaitOverdue.String() || got.reason != "qits-qits-rr-12 PENDING, unchanged for 3 h 10 min" ||
		!got.since.Equal(rr.SubjectStateAt.Add(3*time.Hour)) || *got.waitID != rr.ID {
		t.Errorf("%+v", got)
	}
	recent := attWait("RELEASE_REQUEST", ptr("rr-uuid"), ends, ptr("PENDING"), ptr(attNow.Add(-179*time.Minute)))
	if judge(attAgent(), recent) != nil {
		t.Error("a recent request is overdue")
	}
}

func TestAttentionPriority(t *testing.T) {
	passed := attWait("RELEASE_REQUEST", ptr("rr-1"), ends, ptr("FINALIZED"), ptr(attNow.Add(-20*time.Minute)))
	over := attWait("RELEASE_REQUEST", ptr("rr-2"), ends, ptr("PENDING"), ptr(attNow.Add(-4*time.Hour)))
	blocked := attBlocked("EXPLICIT", 50)
	if code(judge(blocked, over, passed)) != apigen.AttentionCodeWaitSubjectPassed.String() || code(judge(blocked, over)) != apigen.AttentionCodeBlockedNoDesk.String() {
		t.Error("a passed subject beats a block, a block beats an overdue wait")
	}
	idleBlocked := attBlocked("EXPLICIT", 50)
	idleBlocked.WaitingSince = ptr(attNow.Add(-2 * time.Hour))
	if code(judge(idleBlocked)) != apigen.AttentionCodeBlockedNoDesk.String() {
		t.Error("a block beats idleness")
	}
	idleBlocked.DeskAskedAt = &attNow
	if judge(idleBlocked) != nil {
		t.Error("a block excuses idleness once the desk was asked")
	}
	older := attWait("CI_RUN", ptr("11111111-a"), `["SUCCESS"]`, ptr("SUCCESS"), ptr(attNow.Add(-10*time.Minute)))
	older.CreatedAt = attNow.Add(-9 * time.Hour)
	if got := judge(attAgent(), passed, older); *got.waitID != older.ID {
		t.Error("the older wait is named")
	}
	matched := passed
	matched.State = "MATCHED"
	if judge(attAgent(), matched) != nil {
		t.Error("a closed wait counts")
	}
}

func TestAttentionTargetLoginAbsent(t *testing.T) {
	out := &lifecycle.Absence{TargetID: uuid.NewString(), TargetName: "lab", Harness: "claude",
		Since: time.Date(2026, 10, 28, 10, 42, 0, 0, time.UTC)}
	got := evaluateAttention(attAgent(), nil, out, attNow, attConfig)
	if code(got) != apigen.AttentionCodeTargetLoginAbsent.String() || got.reason != "Target lab lost its claude sign-in at 10:42" ||
		!got.since.Equal(out.Since) || got.waitID != nil {
		t.Fatalf("%+v", got)
	}
	for _, run := range []string{apigen.AgentRunStateQueued.String(), apigen.AgentRunStateStopped.String()} {
		a := attAgent()
		a.RunState = run
		if evaluateAttention(a, nil, out, attNow, attConfig) != nil {
			t.Errorf("a %s agent is reported for its target's sign-in", run)
		}
	}
	passed := attWait("RELEASE_REQUEST", ptr("rr-1"), ends, ptr("FINALIZED"), ptr(attNow.Add(-20*time.Minute)))
	idleBlocked := attBlocked("EXPLICIT", 50)
	idleBlocked.WaitingSince = ptr(attNow.Add(-2 * time.Hour))
	for _, c := range []struct {
		a     store.AgentWorktree
		waits []store.AgentWait
	}{{attIdle(42), nil}, {attAgent(), []store.AgentWait{passed}}, {idleBlocked, nil}} {
		if code(evaluateAttention(c.a, c.waits, out, attNow, attConfig)) != apigen.AttentionCodeTargetLoginAbsent.String() {
			t.Error("a signed-out target outranks every other rule")
		}
	}
	if code(evaluateAttention(attAgent(), []store.AgentWait{passed}, nil, attNow, attConfig)) != apigen.AttentionCodeWaitSubjectPassed.String() {
		t.Error("signed in again, the hidden rule holds")
	}
	removed := attAgent()
	removed.State = apigen.AgentStateRemoved.String()
	if evaluateAttention(removed, nil, out, attNow, attConfig) != nil {
		t.Error("an inactive agent is reported")
	}
}

func TestMinutesText(t *testing.T) {
	for s, want := range map[int]string{0: "0 min", 59: "0 min", 2520: "42 min", 3599: "59 min", 3600: "1 h 0 min",
		6000: "1 h 40 min", 11400: "3 h 10 min"} {
		if got := minutesText(time.Duration(s) * time.Second); got != want {
			t.Errorf("%d s: %q, want %q", s, got, want)
		}
	}
}

func TestBlockSourceRules(t *testing.T) {
	unmet := []Need{{QualifiedID: ptr("qits-9"), Status: "REPORTED", Met: false}}
	workItem := func(source *string, itemNeeds []Need) WorkItem {
		return WorkItem{
			QualifiedID: "qits-1",
			Status:      "IMPLEMENTING",
			Archetype:   "TICKET",
			Blocked:     ptr(true),
			BlockSource: source,
			Needs:       itemNeeds,
		}
	}

	// UNMET_NEEDS is not keptBack; outlookOf pauses it and records its unmet needs for needsNote.
	unmetItem := workItem(ptr("UNMET_NEEDS"), unmet)
	if keptBack(unmetItem) {
		t.Fatal("UNMET_NEEDS should not be keptBack")
	}
	if o := outlookOf([]WorkItem{unmetItem}, nil); len(o.goOn) != 0 || len(o.paused) != 1 || o.needs["qits-1"] != "qits-9 at REPORTED" {
		t.Fatalf("UNMET_NEEDS outlook = %+v", o)
	}

	// EXPLICIT and BOTH (including when combined with unmet needs) remain keptBack and suppress needsNote.
	for _, src := range []string{"EXPLICIT", "BOTH"} {
		w := workItem(ptr(src), unmet)
		if !keptBack(w) {
			t.Fatalf("%s should be keptBack", src)
		}
		if o := outlookOf([]WorkItem{w}, nil); len(o.goOn) != 0 || len(o.paused) != 1 || len(o.needs) != 0 {
			t.Fatalf("%s outlook = %+v", src, o)
		}
	}

	// A block with no source remains keptBack.
	if !keptBack(workItem(nil, unmet)) {
		t.Fatal("nil blockSource should be keptBack")
	}

	// AGENT_WAITING is not keptBack and can go on when no needs are unmet.
	waitingItem := workItem(ptr("AGENT_WAITING"), nil)
	if keptBack(waitingItem) {
		t.Fatal("AGENT_WAITING should not be keptBack")
	}
	if o := outlookOf([]WorkItem{waitingItem}, nil); len(o.goOn) != 1 || len(o.paused) != 0 || len(o.needs) != 0 {
		t.Fatalf("AGENT_WAITING outlook = %+v", o)
	}

	// Scheduler and attention block predicates.
	agentWithBlock := func(source *string, author string) store.AgentWorktree {
		a := attAgent()
		a.EntityBlocked = ptr(true)
		a.BlockSource = source
		a.CommissionedTokenSubject = ptr("agent:worker-1")
		if author != "" {
			a.BlockAuthor = ptr(author)
		}
		return a
	}

	for _, c := range []struct {
		name             string
		source           *string
		author           string
		wantSelf         bool
		wantExplicit     bool
		wantByAnother    bool
		wantAttentionExp bool
		wantExemptingBlk bool
	}{
		{"UNMET_NEEDS with no author", ptr("UNMET_NEEDS"), "", false, false, false, false, false},
		{"UNMET_NEEDS with self author", ptr("UNMET_NEEDS"), "agent:worker-1", false, false, false, false, false},
		{"AGENT_WAITING with self author", ptr("AGENT_WAITING"), "agent:worker-1", false, false, false, false, false},
		{"EXPLICIT by self", ptr("EXPLICIT"), "agent:worker-1", true, true, false, true, true},
		{"EXPLICIT by another", ptr("EXPLICIT"), "anna", false, true, true, true, true},
		{"BOTH by self", ptr("BOTH"), "agent:worker-1", true, true, false, true, true},
		{"BOTH by another", ptr("BOTH"), "anna", false, true, true, true, true},
		{"nil source", nil, "anna", false, true, true, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := agentWithBlock(c.source, c.author)
			if got := selfBlocked(a); got != c.wantSelf {
				t.Errorf("selfBlocked = %v, want %v", got, c.wantSelf)
			}
			if got := explicitlyBlocked(a); got != c.wantExplicit {
				t.Errorf("explicitlyBlocked = %v, want %v", got, c.wantExplicit)
			}
			if got := blockedByAnother(a); got != c.wantByAnother {
				t.Errorf("blockedByAnother = %v, want %v", got, c.wantByAnother)
			}
			if got := explicitlyBlockedForAttention(a); got != c.wantAttentionExp {
				t.Errorf("explicitlyBlockedForAttention = %v, want %v", got, c.wantAttentionExp)
			}
			if got := exemptingBlock(a); got != c.wantExemptingBlk {
				t.Errorf("exemptingBlock = %v, want %v", got, c.wantExemptingBlk)
			}
		})
	}
}
