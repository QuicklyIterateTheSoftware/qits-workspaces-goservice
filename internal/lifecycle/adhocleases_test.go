package lifecycle_test

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const cli = "installation-1"

// here is a lifecycle whose qits-system is down, so a call there about an
// ad-hoc lease shows.
func here(t *testing.T) *lt.Env {
	t.Helper()
	e := lt.New(t, lt.DownURL(t))
	lifecycle.SetPause(e.Service, time.Millisecond)
	return e
}

// waiting is an ad-hoc workspace that waits for the claim of its lease.
func waiting(t *testing.T, e *lt.Env) (store.Workspace, string) {
	t.Helper()
	w := adhocSlot(t, e)
	w, err := e.Service.StartAdhoc(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	return w, w.LeaseID.String()
}

func claim(e *lt.Env, id, holder, claimant string) (apigen.ClaimedAdhocLease, error) {
	return e.Service.ClaimAdhocLease(ctx, id, holder, apigen.ClaimAdhocLeaseRequest{Claimant: claimant, Host: "laptop"})
}

func report(e *lt.Env, id, state string) (apigen.AdhocLease, error) {
	return e.Service.ReportAdhocLease(ctx, id, leader, lifecycle.LeaseReport{Claimant: cli, State: state})
}

func mustClaim(t *testing.T, e *lt.Env, id string) apigen.ClaimedAdhocLease {
	t.Helper()
	c, err := claim(e, id, leader, cli)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustReport(t *testing.T, e *lt.Env, id, state, want string) apigen.AdhocLease {
	t.Helper()
	l, err := report(e, id, state)
	if err != nil || l.State.String() != want {
		t.Fatalf("report %s: %v %v, want %s", state, l.State, err, want)
	}
	return l
}

func keptRow(t *testing.T, e *lt.Env, id string) store.AdhocLease {
	t.Helper()
	l, err := q(e).GetAdhocLease(ctx, uuid.MustParse(id))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func isStatus(t *testing.T, e *lt.Env, id int64, want apigen.WorkspaceRuntimeStatus) store.Workspace {
	t.Helper()
	w := row(t, e, id)
	if w.RuntimeStatus != want.String() {
		t.Fatalf("the workspace is %s (%s), want %s", w.RuntimeStatus, str(w.RuntimeError), want)
	}
	return w
}

// runningHere is an ad-hoc workspace that runs with a lease kept here.
func runningHere(t *testing.T, e *lt.Env) (store.Workspace, string) {
	t.Helper()
	w, id := waiting(t, e)
	mustClaim(t, e, id)
	mustReport(t, e, id, "RUNNING", "RUNNING")
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, true, "")
	eventually(t, "RUNNING", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() })
	return row(t, e, w.ID), id
}

// Start, claim, run, stop, start again, replace the machine's container and
// remove, all with a qits-system that is down. Each step shows at once: no
// sweep runs.
func TestAnAdhocWorkspaceWithItsLeaseHere(t *testing.T) {
	e := here(t)
	w, id := waiting(t, e)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusQueued)
	c := mustClaim(t, e, id)
	if c.Spec.Env["QITS_TOKEN"] == "" || c.Spec.Image == "" || c.Spec.Limits.Memory != "6g" || *c.Spec.Limits.OomScoreAdj != 600 ||
		c.Lease.State != apigen.AdhocLeaseStateGranted || c.Lease.WorkspaceRowID != w.ID || c.Lease.Holder != leader || str(c.Lease.Host) != "laptop" {
		t.Fatalf("claimed: %+v", c.Lease)
	}
	if got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning); str(got.Host) != "laptop" {
		t.Fatalf("host: %s", str(got.Host))
	}
	mustReport(t, e, id, "RUNNING", "RUNNING")
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, true, "")
	eventually(t, "RUNNING", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() })
	e.Service.ReconcileLeases(ctx)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)

	if err := e.Service.StopAdhoc(ctx, w.ID, "me"); err != nil {
		t.Fatal(err)
	}
	if got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusStopped); got.LeaseID == nil {
		t.Fatal("the row let go of a lease that is ENDING")
	}
	_, err := claim(e, id, leader, cli)
	refusal(t, err, 409, lifecycle.CodeLeaseEnding)
	mustReport(t, e, id, "RUNNING", "ENDING")
	// Its machine did not stop it yet, so a start is refused after its short wait.
	clock := time.Now()
	lifecycle.SetClock(e.Service, func() time.Time { clock = clock.Add(time.Second); return clock })
	_, err = e.Service.StartAdhoc(ctx, w.ID)
	if r := refusal(t, err, 409, lifecycle.CodeStillStopping); !strings.Contains(r.Message, "on laptop") {
		t.Fatalf("message: %s", r.Message)
	}
	lifecycle.SetClock(e.Service, time.Now)
	mustReport(t, e, id, "ENDED", "ENDED")
	if got := row(t, e, w.ID); got.LeaseID != nil {
		t.Fatal("the row names an ended lease")
	}
	if keptRow(t, e, id).Spec != nil {
		t.Fatal("an ended lease keeps its spec")
	}
	_, err = claim(e, id, leader, cli)
	refusal(t, err, 410, lifecycle.CodeLeaseEnded)
	_, err = report(e, id, "RUNNING")
	refusal(t, err, 410, lifecycle.CodeLeaseEnded)

	again, err := e.Service.StartAdhoc(ctx, w.ID)
	if err != nil || again.LeaseID == nil || again.LeaseID.String() == id {
		t.Fatalf("again: %+v %v", again, err)
	}
	next := again.LeaseID.String()
	mustClaim(t, e, next)
	if err := e.Service.DiscardAdhoc(ctx, w.ID, "removed", true); err != nil {
		t.Fatal(err)
	}
	mustReport(t, e, next, "ENDED", "ENDED")
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, w.ID); got.Status != apigen.WorkspaceStatusAbandoned.String() || got.LeaseID != nil {
		t.Fatalf("removed: %+v", got)
	}
}

// A lease nobody claimed ends with the stop, with nobody to wait for.
func TestAnUnclaimedLeaseHereEndsAtOnce(t *testing.T) {
	e := here(t)
	w, id := waiting(t, e)
	if err := e.Service.StopAdhoc(ctx, w.ID, "me"); err != nil {
		t.Fatal(err)
	}
	if l := keptRow(t, e, id); l.State != "ENDED" || l.Spec != nil || l.EndedAt == nil {
		t.Fatalf("lease: %s", l.State)
	}
	if got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusStopped); got.LeaseID != nil {
		t.Fatal("the row names an ended lease")
	}
	if _, err := e.Service.StartAdhoc(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
}

// A row may name a lease that is not kept here, one that qits-system had: it
// is over, and nobody is asked.
func TestALeaseThatIsNotHereIsOver(t *testing.T) {
	for name, let := range map[string]func(e *lt.Env, id int64) error{
		"reconcile": func(e *lt.Env, _ int64) error { e.Service.ReconcileLeases(ctx); return nil },
		"stop":      func(e *lt.Env, id int64) error { return e.Service.StopAdhoc(ctx, id, "me") },
		"remove":    func(e *lt.Env, id int64) error { return e.Service.DiscardAdhoc(ctx, id, "", true) },
	} {
		e := here(t)
		w, _ := runningHere(t, e)
		if _, err := e.Service.DB.Exec(ctx, "delete from adhoc_lease"); err != nil {
			t.Fatal(err)
		}
		if err := let(e, w.ID); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := row(t, e, w.ID); got.LeaseID != nil || got.CommissionedToken != nil ||
			name != "remove" && got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() {
			t.Errorf("%s: %+v", name, got)
		}
	}
	// A stop that waited for its end when the lease went.
	e := here(t)
	w, id := runningHere(t, e)
	if err := e.Service.StopAdhoc(ctx, w.ID, "me"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.DB.Exec(ctx, "delete from adhoc_lease"); err != nil {
		t.Fatal(err)
	}
	if again, err := e.Service.StartAdhoc(ctx, w.ID); err != nil || again.LeaseID == nil || again.LeaseID.String() == id {
		t.Fatalf("start: %+v %v", again, err)
	}
}

func TestWhoMayClaimAndReport(t *testing.T) {
	e := here(t)
	w, id := waiting(t, e)
	for _, other := range []string{"", "somebody-else"} {
		_, err := claim(e, id, other, cli)
		refusal(t, err, 403, lifecycle.CodeNotYourLease)
		_, err = e.Service.ReportAdhocLease(ctx, id, other, lifecycle.LeaseReport{Claimant: cli, State: "RUNNING"})
		refusal(t, err, 403, lifecycle.CodeNotYourLease)
	}
	for _, unknown := range []string{"nonsense", uuid.NewString()} {
		_, err := claim(e, unknown, leader, cli)
		if r := refusal(t, err, 404, lifecycle.CodeNoSuchLease); r.Message != "No lease "+unknown {
			t.Errorf("message %q", r.Message)
		}
		_, err = report(e, unknown, "RUNNING")
		refusal(t, err, 404, lifecycle.CodeNoSuchLease)
	}
	for _, bad := range []apigen.ClaimAdhocLeaseRequest{{Host: "h"}, {Claimant: " ", Host: "h"}, {Claimant: "c"},
		{Claimant: strings.Repeat("c", 256), Host: "h"}, {Claimant: "c", Host: "a\nb"}} {
		_, err := e.Service.ClaimAdhocLease(ctx, id, leader, bad)
		refusal(t, err, 400, "")
	}
	_, err := report(e, id, "RUNNING")
	refusal(t, err, 409, lifecycle.CodeLeaseNotClaimed)
	first := mustClaim(t, e, id)
	_, err = claim(e, id, leader, "installation-2")
	if r := refusal(t, err, 409, lifecycle.CodeLeaseClaimed); !strings.HasSuffix(r.Message, "on laptop") || strings.Contains(r.Message, "installation-") {
		t.Errorf("message %q", r.Message)
	}
	_, err = e.Service.ReportAdhocLease(ctx, id, leader, lifecycle.LeaseReport{Claimant: "installation-2", State: "RUNNING"})
	refusal(t, err, 409, lifecycle.CodeLeaseClaimed)
	_, err = report(e, id, "QUEUED")
	refusal(t, err, 400, "")
	_, err = e.Service.ReportAdhocLease(ctx, id, leader, lifecycle.LeaseReport{State: "RUNNING"})
	refusal(t, err, 400, "")

	// The same installation may claim again, also when it moved to another name.
	second, err := e.Service.ClaimAdhocLease(ctx, id, leader, apigen.ClaimAdhocLeaseRequest{Claimant: cli, Host: "desktop"})
	if err != nil || second.Spec.Env["QITS_TOKEN"] != first.Spec.Env["QITS_TOKEN"] || !second.Lease.GrantedAt.Equal(*first.Lease.GrantedAt) ||
		str(second.Lease.Host) != "desktop" || str(row(t, e, w.ID).Host) != "desktop" {
		t.Fatalf("claimed again: %+v %v", second.Lease, err)
	}
}

func TestWhatAReportDoes(t *testing.T) {
	for _, c := range []struct {
		first, said, detail string
		exit                int32
		want, wantDetail    string
		runtime             apigen.WorkspaceRuntimeStatus
	}{
		{"", "FAILED", "", 125, "FAILED", "its holder's machine could not start it", apigen.WorkspaceRuntimeStatusFailed},
		{"RUNNING", " exited ", "out\x00 of memory", 137, "EXITED", "out of memory", apigen.WorkspaceRuntimeStatusStopped},
		{"RUNNING", "ENDED", "", 0, "EXITED", "its holder's machine removed its container", apigen.WorkspaceRuntimeStatusStopped},
		{"", "EXITED", strings.Repeat("é", 2001), 1, "EXITED", strings.Repeat("é", 2000), apigen.WorkspaceRuntimeStatusStopped},
	} {
		e := here(t)
		w, id := waiting(t, e)
		mustClaim(t, e, id)
		if c.first != "" {
			if l := mustReport(t, e, id, c.first, c.first); l.StartedAt == nil {
				t.Error("RUNNING has no startedAt")
			}
		}
		l, err := e.Service.ReportAdhocLease(ctx, id, leader, lifecycle.LeaseReport{Claimant: cli, State: c.said, Detail: &c.detail, ExitCode: &c.exit})
		if err != nil || l.State.String() != c.want || str(l.Detail) != c.wantDetail || *l.ExitCode != c.exit || l.EndedAt == nil {
			t.Fatalf("%q: %+v %v", c.said, l, err)
		}
		// This service ends such a lease itself, and the row lets go of it at once.
		if got := isStatus(t, e, w.ID, c.runtime); got.LeaseID != nil || got.CommissionedToken != nil {
			t.Errorf("%q: %+v", c.said, got)
		}
		if k := keptRow(t, e, id); k.State != "ENDED" || k.Spec != nil {
			t.Errorf("%q: the lease is %s", c.said, k.State)
		}
	}
}

// An EXITED lease that is not ended yet is not started again, and its reports change nothing.
func TestAnExitedLeaseIsNotStartedAgain(t *testing.T) {
	e := here(t)
	_, id := waiting(t, e)
	mustClaim(t, e, id)
	if _, err := e.Service.DB.Exec(ctx, "update adhoc_lease set state = 'EXITED' where id = $1", id); err != nil {
		t.Fatal(err)
	}
	_, err := claim(e, id, leader, cli)
	if r := refusal(t, err, 409, lifecycle.CodeLeaseNotRunning); r.Message != "Lease "+id+" is EXITED; it is not started again" {
		t.Errorf("message %q", r.Message)
	}
	mustReport(t, e, id, "RUNNING", "EXITED")
}

// Without reports for the grace a claimed lease ends, in either process and
// once; a report, a claim or a new process gives it the whole time again.
func TestAnUnreportedLeaseEnds(t *testing.T) {
	e := here(t)
	w, id := runningHere(t, e)
	queued, waits := waiting(t, e)
	start := time.Now()
	at := func(d time.Duration) { lifecycle.SetClock(e.Service, func() time.Time { return start.Add(d) }) }
	at(9 * time.Minute)
	e.Service.ReconcileLeases(ctx)
	mustReport(t, e, id, "RUNNING", "RUNNING")
	at(18 * time.Minute)
	e.Service.ReconcileLeases(ctx)
	mustClaim(t, e, id)
	at(27 * time.Minute)
	e.Service.ReconcileLeases(ctx)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)

	// Two processes that sweep at the same time.
	at(29 * time.Minute)
	other := lifecycle.New(&lifecycle.Service{Settings: e.Service.Settings, DB: e.Service.DB, Containers: e.Service.Containers,
		Tokens: e.Tokens, Repositories: e.Repos, Registry: e.Daemons, AgentDaemons: e.Daemons, Agents: e.Agents, Bus: e.Bus, Log: e.Service.Log})
	t.Cleanup(other.Wait)
	lifecycle.SetClock(other, func() time.Time { return start.Add(29 * time.Minute) })
	var wg sync.WaitGroup
	for _, s := range []*lifecycle.Service{e.Service, other} {
		wg.Go(func() { s.ReconcileLeases(ctx) })
	}
	wg.Wait()
	if l := keptRow(t, e, id); l.State != "ENDED" || str(l.Detail) != "no report from laptop for 10m0s" || l.Spec != nil {
		t.Fatalf("lease: %s %s", l.State, str(l.Detail))
	}
	if got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusStopped); got.LeaseID != nil {
		t.Fatal("the row names an ended lease")
	}
	isStatus(t, e, queued.ID, apigen.WorkspaceRuntimeStatusQueued)
	if keptRow(t, e, waits).State != "QUEUED" {
		t.Fatal("an unclaimed lease ended")
	}
}

// A process that has just started ends nothing: no CLI could reach it before.
func TestANewProcessGivesTheWholeGrace(t *testing.T) {
	e := here(t)
	w, id := runningHere(t, e)
	if _, err := e.Service.DB.Exec(ctx, "update adhoc_lease set last_report_at = now() - interval '1 hour' where id = $1", id); err != nil {
		t.Fatal(err)
	}
	e.Service.ReconcileLeases(ctx)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	lifecycle.SetClock(e.Service, func() time.Time { return time.Now().Add(11 * time.Minute) })
	if err := e.Service.StopAdhoc(ctx, w.ID, "me"); err != nil {
		t.Fatal(err)
	}
	e.Service.ReconcileLeases(ctx)
	if l := keptRow(t, e, id); l.State != "ENDED" || !strings.HasSuffix(str(l.Detail), "; no report from laptop for 10m0s") {
		t.Fatalf("an ENDING lease without reports: %s %s", l.State, str(l.Detail))
	}
}

// The reconcile applies a change nobody applied, ends an orphan and deletes
// the old ones, with qits-system down.
func TestTheReconcileOfTheLeasesHere(t *testing.T) {
	e := here(t)
	w, id := waiting(t, e)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.Service.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`update adhoc_lease set state = 'GRANTED', claimant = 'x', host = 'laptop', granted_at = now(), last_report_at = now() where id = $1`, id)
	e.Service.ReconcileLeases(ctx)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)

	other := adhocSlot(t, e)
	orphan, err := q(e).InsertAdhocLease(ctx, store.InsertAdhocLeaseParams{ID: uuid.New(), WorkspaceID: other.ID,
		Holder: leader, Spec: []byte(`{"image":"i"}`), RequestedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Service.StartAdhoc(ctx, other.ID)
	if r := refusal(t, err, 409, "TARGET_UNAVAILABLE"); !strings.Contains(r.Message, "has a live lease already") {
		t.Fatalf("a second lease: %s", r.Message)
	}
	e.Service.ReconcileLeases(ctx)
	if keptRow(t, e, orphan.ID.String()).State != "QUEUED" {
		t.Fatal("a new lease was taken for an orphan")
	}
	exec(`update adhoc_lease set requested_at = now() - interval '3 minutes' where id = $1`, orphan.ID)
	e.Service.ReconcileLeases(ctx)
	if keptRow(t, e, orphan.ID.String()).State != "ENDED" {
		t.Fatal("the orphan was not ended")
	}
	exec(`update adhoc_lease set ended_at = now() - interval '8 days' where id = $1`, orphan.ID)
	e.Service.ReconcileLeases(ctx)
	if _, err := q(e).GetAdhocLease(ctx, orphan.ID); err == nil {
		t.Fatal("an old lease was not deleted")
	}
}

// A database that does not answer is an error, never a lease that is gone.
func TestAFailedReadIsNoEnd(t *testing.T) {
	e := here(t)
	w, id := runningHere(t, e)
	if _, err := e.Service.DB.Exec(ctx, "alter table adhoc_lease rename to away"); err != nil {
		t.Fatal(err)
	}
	refusal(t, e.Service.StopAdhoc(ctx, w.ID, "me"), 409, "TARGET_UNAVAILABLE")
	e.Service.ReconcileLeases(ctx)
	if got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning); got.LeaseID == nil {
		t.Fatal("the row let go of its lease")
	}
	if _, err := e.Service.DB.Exec(ctx, "alter table away rename to adhoc_lease"); err != nil {
		t.Fatal(err)
	}
	mustReport(t, e, id, "RUNNING", "RUNNING")
}

// The daemon that never dials: the lease is asked to end, and its CLI hears it.
func TestADaemonThatNeverDialsEndsTheLeaseHere(t *testing.T) {
	e := here(t)
	w, id := waiting(t, e)
	mustClaim(t, e, id)
	mustReport(t, e, id, "RUNNING", "RUNNING")
	eventually(t, "ENDING", func() bool { return keptRow(t, e, id).State == "ENDING" })
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
	mustReport(t, e, id, "ENDED", "ENDED")
	// A person's machine gets the longer wait.
	if got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed); got.LeaseID != nil || !strings.Contains(str(got.RuntimeError), "3000ms") {
		t.Fatalf("the row: %+v", got)
	}
}

// Neither the claimant nor a secret of the spec is in a log line, an error or a lease.
func TestALeaseHereTellsNoSecret(t *testing.T) {
	e := here(t)
	out := logging(e)
	_, id := waiting(t, e)
	c := mustClaim(t, e, id)
	said, _ := json.Marshal(c.Lease)
	l := mustReport(t, e, id, "RUNNING", "RUNNING")
	again, _ := json.Marshal(l)
	if _, err := e.Service.DB.Exec(ctx, `update adhoc_lease set spec = '{"image": 7, "env": {"A": "hidden-value"}}' where id = $1`, id); err != nil {
		t.Fatal(err)
	}
	_, err := claim(e, id, leader, cli)
	if err == nil {
		t.Fatal("an unreadable spec was given out")
	}
	all := out.String() + string(said) + string(again) + err.Error()
	for _, secret := range []string{cli, c.Spec.Env["QITS_TOKEN"], c.Spec.Env["QITS_WORKSPACE_DAEMON_API_TOKEN"], "hidden-value"} {
		if secret == "" || strings.Contains(all, secret) {
			t.Error("a secret is told, or the spec has none")
		}
	}
	if !strings.Contains(out.String(), "an ad-hoc lease is claimed") {
		t.Error("the claim is not logged")
	}
}

func removedOnes(t *testing.T, e *lt.Env, holder, claimant string, ids ...string) (out []string) {
	t.Helper()
	said, err := e.Service.RemovedAdhocLeases(ctx, holder, apigen.RemovedAdhocLeasesRequest{Claimant: claimant, LeaseIds: ids})
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range said.Removed {
		out = append(out, one.LeaseID+" "+one.WorkspaceID)
	}
	return out
}

// The files on the leader's machine go only by this answer (qits-5784).
func TestOnlyARemovalByTheLeaderIsTold(t *testing.T) {
	e := here(t)
	w, id := runningHere(t, e)
	nobody := func(when string) {
		t.Helper()
		if got := removedOnes(t, e, leader, cli, id); len(got) != 0 {
			t.Fatalf("%s: %v", when, got)
		}
	}
	nobody("it runs")
	if err := e.Service.StopAdhoc(ctx, w.ID, "me"); err != nil {
		t.Fatal(err)
	}
	nobody("it stops")
	mustReport(t, e, id, "ENDED", "ENDED")
	nobody("it is stopped")

	// It is stopped for longer than an ended lease is kept, and then removed.
	lifecycle.SetClock(e.Service, func() time.Time { return time.Now().Add(30 * 24 * time.Hour) })
	e.Service.ReconcileLeases(ctx)
	if err := e.Service.DiscardAdhoc(ctx, w.ID, "removed", true); err != nil {
		t.Fatal(err)
	}
	e.Service.ReconcileLeases(ctx)
	if got := removedOnes(t, e, leader, cli, id, uuid.NewString(), "nonsense"); len(got) != 1 || got[0] != id+" "+w.WorkspaceID {
		t.Fatalf("the leader hears %v", got)
	}
	for who, got := range map[string][]string{
		"another person":       removedOnes(t, e, "somebody-else", cli, id),
		"nobody":               removedOnes(t, e, "", cli, id),
		"another installation": removedOnes(t, e, leader, "installation-2", id),
		"no lease":             removedOnes(t, e, leader, cli),
	} {
		if len(got) != 0 {
			t.Errorf("%s hears %v", who, got)
		}
	}
	for _, bad := range []apigen.RemovedAdhocLeasesRequest{{}, {Claimant: cli, LeaseIds: make([]string, 101)}} {
		_, err := e.Service.RemovedAdhocLeases(ctx, leader, bad)
		refusal(t, err, 400, "")
	}
}

func TestAnotherEndIsNoRemoval(t *testing.T) {
	e := here(t)
	w, id := runningHere(t, e)
	if err := e.Service.DiscardAdhoc(ctx, w.ID, "nobody was left", false); err != nil {
		t.Fatal(err)
	}
	if got := removedOnes(t, e, leader, cli, id); len(got) != 0 {
		t.Fatalf("the platform's own end is told as a removal: %v", got)
	}
}

// Each machine may have files that the other never had, and the platform asked only one for unpushed work.
func TestAWorkspaceOfTwoInstallationsIsNotTold(t *testing.T) {
	e := here(t)
	w, id := runningHere(t, e)
	if err := e.Service.StopAdhoc(ctx, w.ID, "me"); err != nil {
		t.Fatal(err)
	}
	mustReport(t, e, id, "ENDED", "ENDED")
	w, err := e.Service.StartAdhoc(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	second := w.LeaseID.String()
	if _, err := claim(e, second, leader, "installation-2"); err != nil {
		t.Fatal(err)
	}
	if err := e.Service.DiscardAdhoc(ctx, w.ID, "removed", true); err != nil {
		t.Fatal(err)
	}
	if got := append(removedOnes(t, e, leader, cli, id, second), removedOnes(t, e, leader, "installation-2", id, second)...); len(got) != 0 {
		t.Fatalf("told %v", got)
	}
}
