package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The leases of ad-hoc workspaces, which this service keeps itself (qits-5350).
// Such a lease has no target. It waits QUEUED until its holder claims it with
// their CLI, which gets the spec and runs the container on their own machine.
// The CLI's reports take the place of a runner's. Two processes of this service
// run during a deploy, so every change is made under the lease's row lock.

const (
	leaseNameMax   = 255
	leaseDetailMax = 2000
	// maxRemovedLeases is how many leases one question for the removed ones may name.
	maxRemovedLeases = 100
	// keptAfterEnd is how long an ENDED lease stays, as in qits-system.
	keptAfterEnd = 7 * 24 * time.Hour
)

// The codes of the refusals.
const (
	CodeNoSuchLease     = "NO_SUCH_LEASE"
	CodeNotYourLease    = "NOT_YOUR_LEASE"
	CodeLeaseEnded      = "LEASE_ENDED"
	CodeLeaseEnding     = "LEASE_ENDING"
	CodeLeaseNotRunning = "LEASE_NOT_RUNNING"
	CodeLeaseClaimed    = "LEASE_CLAIMED"
	CodeLeaseNotClaimed = "LEASE_NOT_CLAIMED"
	codeLeaseExists     = "LEASE_EXISTS"
)

// leaseKeeper keeps a workspace's lease: qits-system, or this service's table
// for an ad-hoc one. A lease its keeper does not know is over.
type leaseKeeper interface {
	GetLease(ctx context.Context, id string) (leases.Lease, bool, error)
	EndLease(ctx context.Context, id, reason string) (leases.Lease, bool, error)
}

func (s *Service) leasesOf(row store.Workspace) leaseKeeper {
	if row.Adhoc {
		return keptLeases{s}
	}
	return s.Leases
}

type keptLeases struct{ s *Service }

func (k keptLeases) GetLease(ctx context.Context, id string) (leases.Lease, bool, error) {
	return k.s.keptLease(ctx, id)
}

func (k keptLeases) EndLease(ctx context.Context, id, reason string) (leases.Lease, bool, error) {
	return k.s.endKept(ctx, id, reason)
}

// asLease is a lease kept here as the lifecycle reads any.
func asLease(l store.AdhocLease) leases.Lease {
	out := leases.Lease{ID: l.ID.String(), OwnerRef: strconv.FormatInt(l.WorkspaceID, 10),
		State: leases.LeaseState(l.State), Detail: deref(l.Detail), RequestedAt: l.RequestedAt}
	if l.ExitCode != nil {
		code := int(*l.ExitCode)
		out.ExitCode = &code
	}
	return out
}

// leaseView is a lease kept here as the API answers it: no claimant, no spec.
func leaseView(l store.AdhocLease) apigen.AdhocLease {
	return apigen.AdhocLease{ID: l.ID.String(), WorkspaceRowID: l.WorkspaceID, State: enum.Of(apigen.ParseAdhocLeaseState, l.State),
		Detail: l.Detail, ExitCode: l.ExitCode, Holder: l.Holder, Host: l.Host, RequestedAt: l.RequestedAt.UTC(),
		GrantedAt: l.GrantedAt, StartedAt: l.StartedAt, EndedAt: l.EndedAt}
}

// keepLease writes a new lease, QUEUED. A workspace has one at a time.
func (s *Service) keepLease(ctx context.Context, row store.Workspace, from leases.LeaseSpec) (leases.Lease, error) {
	// Field by field: nothing else of a spec goes to a person's machine.
	spec := apigen.ClaimedLeaseSpec{Image: from.Image, Env: from.Env, User: from.User}
	if l := from.Limits; l != nil {
		spec.Limits = &apigen.ClaimedLeaseSpecLimits{Memory: l.Memory, MemorySwap: l.MemorySwap, PidsLimit: l.PidsLimit, Cpus: l.CPUs}
		if l.OOMScoreAdj != nil {
			adj := int32(*l.OOMScoreAdj)
			spec.Limits.OomScoreAdj = &adj
		}
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return leases.Lease{}, errors.New("the spec of an ad-hoc lease could not be written as JSON")
	}
	l, err := s.q.InsertAdhocLease(ctx, store.InsertAdhocLeaseParams{ID: uuid.New(), WorkspaceID: row.ID, Holder: deref(row.Leader),
		Spec: raw, RequestedAt: s.now().UTC()})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.ConstraintName == "uq_adhoc_lease_live" {
		return leases.Lease{}, &leases.Refused{Op: "create a lease", Status: http.StatusConflict, Code: codeLeaseExists,
			Message: fmt.Sprintf("Workspace %d has a live lease already", row.ID)}
	}
	if err != nil {
		return leases.Lease{}, err
	}
	return asLease(l), nil
}

// keptLease reads a lease kept here; kept is false for one that is not.
func (s *Service) keptLease(ctx context.Context, id string) (_ leases.Lease, kept bool, _ error) {
	leaseID, err := uuid.Parse(id)
	if err != nil {
		return leases.Lease{}, false, nil
	}
	l, err := s.q.GetAdhocLease(ctx, leaseID)
	if errors.Is(err, pgx.ErrNoRows) {
		return leases.Lease{}, false, nil
	}
	if err != nil {
		return leases.Lease{}, false, err
	}
	return asLease(l), true, nil
}

// endKept ends a lease kept here; kept is false for one that is not. One whose
// container may run is ENDING until its CLI reports, or the grace is over.
func (s *Service) endKept(ctx context.Context, id, reason string) (_ leases.Lease, kept bool, _ error) {
	leaseID, err := uuid.Parse(id)
	if err != nil {
		return leases.Lease{}, false, nil
	}
	var ended store.AdhocLease
	err = s.tx(ctx, func(q *store.Queries) error {
		l, err := q.LockAdhocLease(ctx, leaseID)
		if err != nil {
			return err
		}
		ended = l
		now := s.now().UTC()
		switch leases.LeaseState(l.State) {
		case leases.StateEnded, leases.StateEnding:
			return nil
		case leases.StateGranted, leases.StateRunning:
			l.State, l.EndingSince = string(leases.StateEnding), &now
		default:
			l.State, l.EndedAt = string(leases.StateEnded), &now
		}
		if why := strings.TrimSpace(reason); why != "" {
			l.Detail = &why
		}
		ended, err = q.UpdateAdhocLease(ctx, leaseUpdate(l))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return leases.Lease{}, false, nil
	}
	if err != nil {
		return leases.Lease{}, false, err
	}
	return asLease(ended), true, nil
}

func leaseUpdate(l store.AdhocLease) store.UpdateAdhocLeaseParams {
	return store.UpdateAdhocLeaseParams{ID: l.ID, State: l.State, Detail: l.Detail, ExitCode: l.ExitCode, StartedAt: l.StartedAt,
		LastReportAt: l.LastReportAt, EndingSince: l.EndingSince, EndedAt: l.EndedAt}
}

// endLease ends row's lease for a caller that does not write the row.
// qits-system tells of the end in an event; of one kept here nothing would.
func (s *Service) endLease(ctx context.Context, row store.Workspace, id, reason string) error {
	l, found, err := s.leasesOf(row).EndLease(ctx, id, reason)
	if row.Adhoc && found {
		s.leaseMoved(ctx, l)
	}
	return err
}

// leaseMoved is what onLeaseChanged is for a lease at qits-system. A caller
// that goes away does not stop it: the lease has moved.
func (s *Service) leaseMoved(ctx context.Context, l leases.Lease) {
	if s.observe(context.WithoutCancel(ctx), l, true) == changed {
		s.Agents.Kick()
	}
}

// --- the holder's CLI -----------------------------------------------------------------------

func leaseRefused(status int, code, format string, args ...any) *Refusal {
	return &Refusal{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

func noSuchLease(id string) *Refusal {
	return leaseRefused(http.StatusNotFound, CodeNoSuchLease, "No lease %s", id)
}

func claimedElsewhere(l store.AdhocLease) *Refusal {
	return leaseRefused(http.StatusConflict, CodeLeaseClaimed, "Lease %s is claimed by another installation, on %s", l.ID, deref(l.Host))
}

// validLeaseName accepts a non-blank text of at most leaseNameMax bytes without control characters.
func validLeaseName(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= leaseNameMax && strings.IndexFunc(s, unicode.IsControl) < 0
}

// lockForHolder reads and locks a lease that is not over, and refuses a caller
// who is not its holder.
func lockForHolder(ctx context.Context, q *store.Queries, id uuid.UUID, holder string) (store.AdhocLease, error) {
	l, err := q.LockAdhocLease(ctx, id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return l, noSuchLease(id.String())
	case err != nil:
		return l, err
	case holder == "" || l.Holder != holder:
		return l, leaseRefused(http.StatusForbidden, CodeNotYourLease, "Lease %s is another person's; only its holder claims it and reports on it", id)
	case l.State == string(leases.StateEnded):
		why := ""
		if d := deref(l.Detail); d != "" {
			why = ": " + d
		}
		return l, leaseRefused(http.StatusGone, CodeLeaseEnded, "Lease %s is ENDED%s", id, why)
	}
	return l, nil
}

// ClaimAdhocLease gives the lease and its spec to its holder's CLI. holder is
// the calling person's subject, "" for anybody else. The same installation may
// claim it again while it runs and gets the same answer; that counts as a report.
func (s *Service) ClaimAdhocLease(ctx context.Context, id, holder string, in apigen.ClaimAdhocLeaseRequest) (none apigen.ClaimedAdhocLease, _ error) {
	leaseID, err := uuid.Parse(id)
	if err != nil {
		return none, noSuchLease(id)
	}
	if !validLeaseName(in.Claimant) || !validLeaseName(in.Host) {
		return none, leaseRefused(http.StatusBadRequest, "", "A claim needs a claimant and a host, each at most %d characters", leaseNameMax)
	}
	var claimed store.AdhocLease
	var spec apigen.ClaimedLeaseSpec
	var moved bool
	err = s.tx(ctx, func(q *store.Queries) error {
		l, err := lockForHolder(ctx, q, leaseID, holder)
		if err != nil {
			return err
		}
		if l.Claimant != nil && *l.Claimant != in.Claimant {
			return claimedElsewhere(l)
		}
		switch leases.LeaseState(l.State) {
		case leases.StateQueued, leases.StateGranted, leases.StateRunning:
		case leases.StateEnding:
			return leaseRefused(http.StatusConflict, CodeLeaseEnding, "Lease %s is ENDING; stop its container and report ENDED", id)
		default:
			return leaseRefused(http.StatusConflict, CodeLeaseNotRunning, "Lease %s is %s; it is not started again", id, l.State)
		}
		if json.Unmarshal(l.Spec, &spec) != nil {
			return fmt.Errorf("the spec of lease %s is not readable", id) // not why: that could show a value
		}
		moved = l.State == string(leases.StateQueued) || deref(l.Host) != in.Host
		claimed, err = q.ClaimAdhocLease(ctx, store.ClaimAdhocLeaseParams{ID: leaseID, Claimant: in.Claimant, Host: in.Host, At: s.now().UTC()})
		return err
	})
	if err != nil {
		return none, err
	}
	if moved {
		s.log().Info("an ad-hoc lease is claimed", "lease", id, "workspace", claimed.WorkspaceID, "host", in.Host)
		s.leaseMoved(ctx, asLease(claimed))
	}
	return apigen.ClaimedAdhocLease{Lease: leaseView(claimed), Spec: spec}, nil
}

// LeaseReport is what the holder's CLI says of its container.
type LeaseReport struct {
	Claimant string
	State    string
	Detail   *string
	ExitCode *int32
}

// ReportAdhocLease takes a report. The answer's state tells the CLI more:
// ENDING asks it to stop the container and report ENDED.
func (s *Service) ReportAdhocLease(ctx context.Context, id, holder string, in LeaseReport) (none apigen.AdhocLease, _ error) {
	leaseID, err := uuid.Parse(id)
	if err != nil {
		return none, noSuchLease(id)
	}
	if !validLeaseName(in.Claimant) {
		return none, leaseRefused(http.StatusBadRequest, "", "A report needs the claimant of the claim")
	}
	said := leases.LeaseState(strings.ToUpper(strings.TrimSpace(in.State)))
	switch said {
	case leases.StateRunning, leases.StateExited, leases.StateFailed, leases.StateEnded:
	default:
		return none, leaseRefused(http.StatusBadRequest, "", "A report's state is RUNNING, EXITED, FAILED or ENDED")
	}
	var reported store.AdhocLease
	var moved bool
	err = s.tx(ctx, func(q *store.Queries) error {
		l, err := lockForHolder(ctx, q, leaseID, holder)
		if err != nil {
			return err
		}
		if l.Claimant == nil {
			return leaseRefused(http.StatusConflict, CodeLeaseNotClaimed, "Lease %s is not claimed; claim it first", id)
		}
		if *l.Claimant != in.Claimant {
			return claimedElsewhere(l)
		}
		now := s.now().UTC()
		l.LastReportAt = &now
		moved = applyReport(&l, said, reportDetail(said, in.Detail), in.ExitCode, now)
		reported, err = q.UpdateAdhocLease(ctx, leaseUpdate(l))
		return err
	})
	if err != nil {
		return none, err
	}
	if moved {
		s.leaseMoved(ctx, asLease(reported))
	}
	return leaseView(reported), nil
}

// applyReport moves a claimed lease by a report, and tells whether it moved.
func applyReport(l *store.AdhocLease, said leases.LeaseState, detail *string, exitCode *int32, now time.Time) bool {
	switch leases.LeaseState(l.State) {
	case leases.StateEnding:
		if said == leases.StateRunning {
			return false
		}
		// The container is gone, whatever its last word: the end that was asked for is done.
		l.State, l.EndedAt = string(leases.StateEnded), &now
		return true
	case leases.StateGranted, leases.StateRunning:
		if said == leases.StateRunning {
			if l.State == string(said) {
				return false
			}
			l.State, l.StartedAt, l.Detail = string(said), &now, nil
			return true
		}
		if said == leases.StateEnded {
			said = leases.StateExited // ENDED is this service's word
		}
		l.State, l.ExitCode, l.Detail, l.EndedAt = string(said), exitCode, detail, &now
		return true
	}
	return false
}

// reportDetail is the detail of a report: what the CLI said, cut to
// leaseDetailMax characters, or a text for a state that needs one.
func reportDetail(said leases.LeaseState, given *string) *string {
	d := strings.TrimSpace(strings.ReplaceAll(deref(given), "\x00", ""))
	if r := []rune(d); len(r) > leaseDetailMax {
		d = string(r[:leaseDetailMax])
	}
	if d == "" {
		switch said {
		case leases.StateFailed:
			d = "its holder's machine could not start it"
		case leases.StateEnded:
			d = "its holder's machine removed its container"
		}
	}
	return nullable(d)
}

// RemovedAdhocLeases are those of the leases whose workspace its leader, the calling person, removed. Nothing else
// says that files on their machine may go: an ended or unknown lease does not (qits-5784).
func (s *Service) RemovedAdhocLeases(ctx context.Context, holder string, in apigen.RemovedAdhocLeasesRequest) (none apigen.RemovedAdhocLeases, _ error) {
	if !validLeaseName(in.Claimant) {
		return none, leaseRefused(http.StatusBadRequest, "", "The question needs the claimant of the claims")
	}
	if len(in.LeaseIds) > maxRemovedLeases {
		return none, leaseRefused(http.StatusBadRequest, "", "At most %d leases at once", maxRemovedLeases)
	}
	var ids []uuid.UUID
	for _, id := range in.LeaseIds {
		if one, err := uuid.Parse(id); err == nil {
			ids = append(ids, one)
		}
	}
	rows, err := s.q.ListRemovedAdhocLeases(ctx, store.ListRemovedAdhocLeasesParams{Ids: ids, Holder: holder, Claimant: in.Claimant})
	if err != nil {
		return none, err
	}
	out := apigen.RemovedAdhocLeases{Removed: []apigen.RemovedAdhocLease{}}
	for _, r := range rows {
		out.Removed = append(out.Removed, apigen.RemovedAdhocLease{LeaseID: r.ID.String(), WorkspaceID: r.WorkspaceID})
	}
	return out, nil
}

// --- the sweeps -----------------------------------------------------------------------------

// endUnreported ends every claimed lease whose CLI did not report for
// AdhocReportGrace. The CLI learns of it from the refusal of its next report.
// No CLI could report while this service or its database was away, so each
// lease gets the whole time again after that.
func (s *Service) endUnreported(ctx context.Context, now time.Time) {
	since := now.Add(-s.Settings.AdhocReportGrace)
	ids, err := s.q.ListUnreportedAdhocLeases(ctx, since)
	if err != nil {
		s.reportable = now
		s.log().Warn("could not read the ad-hoc leases without reports", "error", err)
		return
	}
	if since.Before(s.reportable) {
		return
	}
	for _, id := range ids {
		var ended *store.AdhocLease
		err := s.tx(ctx, func(q *store.Queries) error {
			l, err := q.LockAdhocLease(ctx, id)
			if err != nil {
				return err
			}
			// Since the list was read a report may have come in, or the other process ended it.
			state := leases.LeaseState(l.State)
			if state != leases.StateGranted && state != leases.StateRunning && state != leases.StateEnding ||
				l.LastReportAt == nil || l.LastReportAt.After(since) {
				return nil
			}
			detail := fmt.Sprintf("no report from %s for %s", deref(l.Host), s.Settings.AdhocReportGrace)
			if state == leases.StateEnding && deref(l.Detail) != "" {
				detail = *l.Detail + "; " + detail
			}
			at := now.UTC()
			l.State, l.EndedAt, l.Detail = string(leases.StateEnded), &at, &detail
			l, err = q.UpdateAdhocLease(ctx, leaseUpdate(l))
			ended = &l
			return err
		})
		if err != nil {
			s.log().Warn("an ad-hoc lease without reports was not ended", "lease", id, "error", err)
			continue
		}
		if ended != nil {
			s.log().Warn("ended an ad-hoc lease without reports", "lease", id, "workspace", ended.WorkspaceID, "host", deref(ended.Host))
			s.leaseMoved(ctx, asLease(*ended))
		}
	}
}

// pruneKept deletes the leases that ended keptAfterEnd ago, but for those that a removal is told by.
func (s *Service) pruneKept(ctx context.Context, now time.Time) {
	if _, err := s.q.DeleteEndedAdhocLeases(ctx, now.Add(-keptAfterEnd)); err != nil {
		s.log().Warn("could not delete the old ad-hoc leases; the next pass tries again", "error", err)
	}
}
