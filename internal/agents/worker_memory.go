package agents

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Refusal codes for worker memory requests (qits-5869).
const (
	CodeNotAWorker              = "NOT_A_WORKER"
	CodeItemNotHeld             = "ITEM_NOT_HELD"
	CodeMemoryRequestPending    = "MEMORY_REQUEST_PENDING"
	CodeExceedsInitialMemory    = "EXCEEDS_INITIAL_MEMORY"
	CodeMemoryRequestNotPending = "MEMORY_REQUEST_NOT_PENDING"
	CodeWorkerEnded             = "WORKER_ENDED"

	maxMemoryReason = 1000
	recentLimit     = 20
)

func isTerminalForMemory(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "VERIFIED", "DONE", "DROPPED", "RESOLVED", "OBSOLETE":
		return true
	}
	return false
}

func formatMemorySize(mb int32) string {
	if mb%1024 == 0 {
		return fmt.Sprintf("%d GB (%d MiB)", mb/1024, mb)
	}
	return fmt.Sprintf("%d MiB", mb)
}

func (s *Service) workerNameOf(ctx context.Context, agentID uuid.UUID, cache map[uuid.UUID]string) string {
	if cache != nil {
		if name, ok := cache[agentID]; ok {
			return name
		}
	}
	a, found, err := s.getAgent(ctx, agentID)
	name := ""
	if err == nil && found {
		name = deref(a.AgentName)
	}
	if cache != nil {
		cache[agentID] = name
	}
	return name
}

func workerMemoryRequestView(r store.WorkerMemoryRequest, workerName string) apigen.WorkerMemoryRequest {
	return apigen.WorkerMemoryRequest{
		ID:              r.ID.String(),
		AgentID:         r.AgentID.String(),
		WorkerName:      workerName,
		ItemQualifiedID: r.ItemQualifiedID,
		AskedMb:         r.AskedMb,
		RequestedMb:     r.RequestedMb,
		GrantedMb:       r.GrantedMb,
		Reason:          r.Reason,
		State:           enum.Of(apigen.ParseWorkerMemoryRequestState, r.State),
		DecidedBy:       r.DecidedBy,
		DecidedAt:       r.DecidedAt,
		DecisionReason:  r.DecisionReason,
		WaitingForRoom:  r.WaitingForRoom,
		RoomNotifiedAt:  r.RoomNotifiedAt,
		AppliedAt:       r.AppliedAt,
		EndedAt:         r.EndedAt,
		EndedReason:     r.EndedReason,
		CreatedAt:       r.CreatedAt,
	}
}

func (s *Service) resolveCallingWorker(ctx context.Context, subject string) (store.Worker, store.AgentWorktree, error) {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return store.Worker{}, store.AgentWorktree{}, &lifecycle.Refusal{
			Status:  http.StatusForbidden,
			Code:    CodeNotAWorker,
			Message: "Only live workers may request memory.",
		}
	}
	a, err := s.q.FindActiveAgentByTokenSubject(ctx, subject)
	if err != nil || !isWorker(a) {
		return store.Worker{}, store.AgentWorktree{}, &lifecycle.Refusal{
			Status:  http.StatusForbidden,
			Code:    CodeNotAWorker,
			Message: "Only live workers may request memory.",
		}
	}
	w, err := s.q.GetWorker(ctx, a.ID)
	if err != nil || w.EndedAt != nil {
		return store.Worker{}, store.AgentWorktree{}, &lifecycle.Refusal{
			Status:  http.StatusForbidden,
			Code:    CodeNotAWorker,
			Message: "Only live workers may request memory.",
		}
	}
	return w, a, nil
}

func (s *Service) resolveWorkerByRef(ctx context.Context, ref string) (store.Worker, store.AgentWorktree, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return store.Worker{}, store.AgentWorktree{}, badRequest("worker is required")
	}
	var w store.Worker
	var err error
	if id, parseErr := uuid.Parse(ref); parseErr == nil {
		w, err = s.q.GetWorker(ctx, id)
	} else {
		w, err = s.q.GetWorkerByName(ctx, ref)
	}
	if isNoRows(err) {
		return store.Worker{}, store.AgentWorktree{}, notFound("Worker not found: " + ref)
	}
	if err != nil {
		return store.Worker{}, store.AgentWorktree{}, err
	}
	a, err := s.require(ctx, w.AgentID)
	if err != nil {
		return store.Worker{}, store.AgentWorktree{}, err
	}
	return w, a, nil
}

func (s *Service) workerInitialMb(ctx context.Context, w store.Worker) int32 {
	if w.InitialMemoryMb != nil && *w.InitialMemoryMb > 0 {
		return *w.InitialMemoryMb
	}
	if w.WorkspaceID != nil {
		if row, err := s.workspace(ctx, *w.WorkspaceID); err == nil && row != nil && row.ContainerMemoryMb != nil && *row.ContainerMemoryMb > 0 {
			return *row.ContainerMemoryMb
		}
	}
	return int32(s.WorkerMemoryMb)
}

func (s *Service) workerMemorySnapshot(ctx context.Context, w store.Worker) (lifecycle.WorkerMemorySnapshot, error) {
	if s.Lifecycle != nil {
		snap, err := s.Lifecycle.WorkerMemorySnapshot(ctx, w.AgentID)
		if err == nil && snap.InitialMemoryMb > 0 {
			return snap, nil
		}
	}
	initialMb := s.workerInitialMb(ctx, w)
	grantMb, err := s.q.MaxGrantedMemoryMbByAgent(ctx, w.AgentID)
	if err != nil {
		return lifecycle.WorkerMemorySnapshot{}, err
	}
	snap := lifecycle.WorkerMemorySnapshot{
		InitialMemoryMb: initialMb,
		RuleMemoryMb:    initialMb,
		GrantMemoryMb:   grantMb,
		TargetMemoryMb:  initialMb,
	}
	if w.WorkspaceID != nil {
		if row, err := s.workspace(ctx, *w.WorkspaceID); err == nil && row != nil {
			snap.CurrentMemoryMb = row.ContainerMemoryMb
			if row.ContainerMemoryTargetMb != nil {
				snap.TargetMemoryMb = *row.ContainerMemoryTargetMb
			}
			snap.Node = row.Node
		}
	}
	return snap, nil
}

func (s *Service) findHeldOpenClaim(ctx context.Context, agentID uuid.UUID, itemRef string) (store.StandingAgentClaim, bool, error) {
	itemRef = strings.TrimSpace(itemRef)
	claims, err := s.q.ListOpenStandingClaimsByAgent(ctx, agentID)
	if err != nil {
		return store.StandingAgentClaim{}, false, err
	}
	for _, c := range claims {
		if isTerminalForMemory(deref(c.EntityStatus)) {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(c.QualifiedID), itemRef) ||
			(c.EntityID != nil && strings.EqualFold(strings.TrimSpace(*c.EntityID), itemRef)) {
			return c, true, nil
		}
	}
	return store.StandingAgentClaim{}, false, nil
}

// RequestWorkerMemory lets a live worker ask the delivery desk for more memory for one open item (qits-5869).
func (s *Service) RequestWorkerMemory(ctx context.Context, subject string, gb int32, item, reason string) (apigen.WorkerMemoryRequestResult, error) {
	w, a, err := s.resolveCallingWorker(ctx, subject)
	if err != nil {
		return apigen.WorkerMemoryRequestResult{}, err
	}
	item = strings.TrimSpace(item)
	reason = strings.TrimSpace(reason)
	switch {
	case gb < 1:
		return apigen.WorkerMemoryRequestResult{}, badRequest("gb must be at least 1")
	case item == "":
		return apigen.WorkerMemoryRequestResult{}, badRequest("item is required")
	case reason == "":
		return apigen.WorkerMemoryRequestResult{}, badRequest("reason is required")
	case len(reason) > maxMemoryReason:
		return apigen.WorkerMemoryRequestResult{}, badRequest("reason is too long")
	}

	claim, held, err := s.findHeldOpenClaim(ctx, w.AgentID, item)
	if err != nil {
		return apigen.WorkerMemoryRequestResult{}, err
	}
	if !held {
		return apigen.WorkerMemoryRequestResult{}, conflict(CodeItemNotHeld, "Worker "+deref(a.AgentName)+" does not hold open item "+item+".")
	}
	itemEntityID := cmp.Or(strings.TrimSpace(deref(claim.EntityID)), claim.QualifiedID)

	if existing, err := s.q.FindPendingWorkerMemoryRequestByAgentAndItem(ctx, store.FindPendingWorkerMemoryRequestByAgentAndItemParams{
		AgentID:         w.AgentID,
		ItemEntityID:    itemEntityID,
		ItemQualifiedID: claim.QualifiedID,
	}); err == nil {
		return apigen.WorkerMemoryRequestResult{}, conflict(CodeMemoryRequestPending,
			"A memory request is already pending for "+claim.QualifiedID+" (request "+existing.ID.String()+").")
	} else if !isNoRows(err) {
		return apigen.WorkerMemoryRequestResult{}, err
	}

	snap, err := s.workerMemorySnapshot(ctx, w)
	if err != nil {
		return apigen.WorkerMemoryRequestResult{}, err
	}
	initialMb := snap.InitialMemoryMb
	if initialMb <= 0 {
		initialMb = s.workerInitialMb(ctx, w)
	}
	askedMb := gb * 1024
	requestedMb := askedMb
	cappedToInitial := false
	if initialMb > 0 && requestedMb > initialMb {
		requestedMb = initialMb
		cappedToInitial = true
	}

	now := s.now().Truncate(time.Microsecond)
	row, err := s.q.InsertWorkerMemoryRequest(ctx, store.InsertWorkerMemoryRequestParams{
		ID:              uuid.Must(uuid.NewV7()),
		AgentID:         w.AgentID,
		ItemQualifiedID: claim.QualifiedID,
		ItemEntityID:    itemEntityID,
		AskedMb:         askedMb,
		RequestedMb:     requestedMb,
		Reason:          reason,
		CreatedAt:       now,
	})
	if uniqueViolation(err) {
		if existing, fErr := s.q.FindPendingWorkerMemoryRequestByAgentAndItem(ctx, store.FindPendingWorkerMemoryRequestByAgentAndItemParams{
			AgentID:         w.AgentID,
			ItemEntityID:    itemEntityID,
			ItemQualifiedID: claim.QualifiedID,
		}); fErr == nil {
			return apigen.WorkerMemoryRequestResult{}, conflict(CodeMemoryRequestPending,
				"A memory request is already pending for "+claim.QualifiedID+" (request "+existing.ID.String()+").")
		}
		return apigen.WorkerMemoryRequestResult{}, conflict(CodeMemoryRequestPending,
			"A memory request is already pending for "+claim.QualifiedID+".")
	}
	if err != nil {
		return apigen.WorkerMemoryRequestResult{}, err
	}

	workerName := deref(a.AgentName)
	s.announce(ctx, EventWorkerMemoryRequested, now, a.Repository().Key(), itemEntityID, &WorkerMemoryRequested{
		RequestID:        row.ID.String(),
		AgentID:          w.AgentID.String(),
		WorkerName:       workerName,
		ItemQualifiedID:  row.ItemQualifiedID,
		ItemEntityID:     row.ItemEntityID,
		AskedMb:          row.AskedMb,
		RequestedMb:      row.RequestedMb,
		InitialMemoryMb:  initialMb,
		CappedToInitial:  cappedToInitial,
		Reason:           row.Reason,
		CurrentMemoryMb:  snap.CurrentMemoryMb,
		UsedMemoryMb:     snap.UsedMemoryMb,
		Node:             snap.Node,
		NodeFreeMemoryMb: snap.NodeFreeMemoryMb,
	})

	msg := fmt.Sprintf("Requested %s for %s (request %s). The delivery desk has been notified.",
		formatMemorySize(requestedMb), row.ItemQualifiedID, row.ID.String())
	if cappedToInitial {
		msg = fmt.Sprintf("Requested %s for %s was cut to your initial allotment of %s (request %s). The delivery desk has been notified.",
			formatMemorySize(askedMb), row.ItemQualifiedID, formatMemorySize(initialMb), row.ID.String())
	}

	return apigen.WorkerMemoryRequestResult{
		Request:          workerMemoryRequestView(row, workerName),
		CurrentMemoryMb:  snap.CurrentMemoryMb,
		UsedMemoryMb:     snap.UsedMemoryMb,
		InitialMemoryMb:  initialMb,
		Node:             snap.Node,
		NodeFreeMemoryMb: snap.NodeFreeMemoryMb,
		CappedToInitial:  cappedToInitial,
		Message:          msg,
	}, nil
}

// GetWorkerMemoryStatus returns a worker's live memory status, grants, and recent requests (qits-5869).
func (s *Service) GetWorkerMemoryStatus(ctx context.Context, subject string, isAgentOnly bool, workerRef string) (apigen.WorkerMemoryStatus, error) {
	var w store.Worker
	var a store.AgentWorktree
	var err error
	if strings.TrimSpace(workerRef) != "" {
		w, a, err = s.resolveWorkerByRef(ctx, workerRef)
	} else if isAgentOnly {
		w, a, err = s.resolveCallingWorker(ctx, subject)
	} else {
		return apigen.WorkerMemoryStatus{}, badRequest("worker is required")
	}
	if err != nil {
		return apigen.WorkerMemoryStatus{}, err
	}

	snap, err := s.workerMemorySnapshot(ctx, w)
	if err != nil {
		return apigen.WorkerMemoryStatus{}, err
	}
	grants, err := s.q.ListActiveGrantsByAgent(ctx, w.AgentID)
	if err != nil {
		return apigen.WorkerMemoryStatus{}, err
	}
	recent, err := s.q.ListRecentWorkerMemoryRequestsByAgent(ctx, store.ListRecentWorkerMemoryRequestsByAgentParams{
		AgentID: w.AgentID,
		MaxRows: recentLimit,
	})
	if err != nil {
		return apigen.WorkerMemoryStatus{}, err
	}

	workerName := deref(a.AgentName)
	activeViews := make([]apigen.WorkerMemoryRequest, 0, len(grants))
	waitingForRoom := false
	for _, g := range grants {
		if g.WaitingForRoom {
			waitingForRoom = true
		}
		activeViews = append(activeViews, workerMemoryRequestView(g, workerName))
	}
	recentViews := make([]apigen.WorkerMemoryRequest, 0, len(recent))
	for _, r := range recent {
		recentViews = append(recentViews, workerMemoryRequestView(r, workerName))
	}

	var targetPtr *int32
	if snap.TargetMemoryMb > 0 {
		v := snap.TargetMemoryMb
		targetPtr = &v
	}

	return apigen.WorkerMemoryStatus{
		WorkerID:         w.AgentID.String(),
		WorkerName:       workerName,
		MemoryMb:         snap.CurrentMemoryMb,
		MemoryTargetMb:   targetPtr,
		InitialMemoryMb:  snap.InitialMemoryMb,
		RuleMemoryMb:     snap.RuleMemoryMb,
		GrantMemoryMb:    snap.GrantMemoryMb,
		UsedMemoryMb:     snap.UsedMemoryMb,
		Node:             snap.Node,
		NodeFreeMemoryMb: snap.NodeFreeMemoryMb,
		WaitingForRoom:   waitingForRoom,
		ActiveGrants:     activeViews,
		RecentRequests:   recentViews,
	}, nil
}

// ListWorkerMemoryRequests lists worker memory requests (qits-5869).
func (s *Service) ListWorkerMemoryRequests(ctx context.Context, state *apigen.WorkerMemoryRequestState, workerRef string, includeAll bool) (apigen.WorkerMemoryRequestList, error) {
	var agentID *uuid.UUID
	if strings.TrimSpace(workerRef) != "" {
		w, _, err := s.resolveWorkerByRef(ctx, workerRef)
		if err != nil {
			return apigen.WorkerMemoryRequestList{}, err
		}
		id := w.AgentID
		agentID = &id
	}
	var stateStr *string
	if state != nil && !state.IsZero() {
		v := state.String()
		stateStr = &v
	}
	rows, err := s.q.ListWorkerMemoryRequests(ctx, store.ListWorkerMemoryRequestsParams{
		AgentID:    agentID,
		State:      stateStr,
		IncludeAll: includeAll,
	})
	if err != nil {
		return apigen.WorkerMemoryRequestList{}, err
	}
	names := map[uuid.UUID]string{}
	out := make([]apigen.WorkerMemoryRequest, 0, len(rows))
	for _, r := range rows {
		out = append(out, workerMemoryRequestView(r, s.workerNameOf(ctx, r.AgentID, names)))
	}
	return apigen.WorkerMemoryRequestList{Requests: out}, nil
}

// GrantWorkerMemoryRequest approves a PENDING memory request and attempts live growth (qits-5869).
func (s *Service) GrantWorkerMemoryRequest(ctx context.Context, id uuid.UUID, gbPtr *int32, reason, by string) (apigen.WorkerMemoryGrantResult, error) {
	reason = strings.TrimSpace(reason)
	if len(reason) > maxMemoryReason {
		return apigen.WorkerMemoryGrantResult{}, badRequest("reason is too long")
	}
	if gbPtr != nil && *gbPtr < 1 {
		return apigen.WorkerMemoryGrantResult{}, badRequest("gb must be at least 1")
	}

	var req store.WorkerMemoryRequest
	var w store.Worker
	var a store.AgentWorktree
	now := s.now().Truncate(time.Microsecond)

	err := s.tx(ctx, func(q *store.Queries) error {
		locked, err := q.LockWorkerMemoryRequest(ctx, id)
		if isNoRows(err) {
			return notFound("Memory request not found: " + id.String())
		}
		if err != nil {
			return err
		}
		if locked.State != apigen.WorkerMemoryRequestStatePending.String() {
			return conflict(CodeMemoryRequestNotPending, "Memory request "+id.String()+" is "+locked.State+", not PENDING.")
		}
		worker, err := q.GetWorker(ctx, locked.AgentID)
		if isNoRows(err) || (err == nil && worker.EndedAt != nil) {
			return conflict(CodeWorkerEnded, "Worker has ended; memory request cannot be granted.")
		}
		if err != nil {
			return err
		}
		agent, err := q.GetAgent(ctx, locked.AgentID)
		if err != nil {
			return err
		}
		if _, held, err := s.findHeldOpenClaim(ctx, locked.AgentID, locked.ItemQualifiedID); err != nil {
			return err
		} else if !held {
			return conflict(CodeItemNotHeld, "Worker no longer holds open item "+locked.ItemQualifiedID+".")
		}
		initialMb := s.workerInitialMb(ctx, worker)
		grantedMb := locked.RequestedMb
		if gbPtr != nil {
			grantedMb = *gbPtr * 1024
			if initialMb > 0 && grantedMb > initialMb {
				return &lifecycle.Refusal{
					Status:  http.StatusBadRequest,
					Code:    CodeExceedsInitialMemory,
					Message: fmt.Sprintf("Cannot grant %s: exceeds worker's initial allotment of %s.", formatMemorySize(grantedMb), formatMemorySize(initialMb)),
				}
			}
		}
		if _, err := q.SupersedeGrantedWorkerMemoryRequests(ctx, store.SupersedeGrantedWorkerMemoryRequestsParams{
			AgentID:         locked.AgentID,
			ExcludeID:       locked.ID,
			ItemEntityID:    locked.ItemEntityID,
			ItemQualifiedID: locked.ItemQualifiedID,
			EndedAt:         &now,
		}); err != nil {
			return err
		}
		updated, err := q.GrantWorkerMemoryRequest(ctx, store.GrantWorkerMemoryRequestParams{
			ID:             locked.ID,
			GrantedMb:      &grantedMb,
			DecidedBy:      &by,
			DecidedAt:      &now,
			DecisionReason: trimmed(&reason),
		})
		if err != nil {
			return err
		}
		req, w, a = updated, worker, agent
		return nil
	})
	if err != nil {
		return apigen.WorkerMemoryGrantResult{}, err
	}

	grantedMb := int32(0)
	if req.GrantedMb != nil {
		grantedMb = *req.GrantedMb
	}

	var applyRes lifecycle.WorkerMemoryApplyResult
	if w.WorkspaceID != nil && s.Lifecycle != nil {
		res, err := s.Lifecycle.ApplyWorkerMemoryGrant(ctx, *w.WorkspaceID)
		if err != nil {
			applyRes = lifecycle.WorkerMemoryApplyResult{
				Applied:        false,
				TargetMemoryMb: grantedMb,
				Reason:         err.Error(),
			}
		} else {
			applyRes = res
		}
	} else {
		applyRes = lifecycle.WorkerMemoryApplyResult{
			Applied:        false,
			TargetMemoryMb: grantedMb,
			Reason:         "worker has no running workspace container",
		}
	}

	var msg, workerNotice string
	switch {
	case applyRes.Applied:
		appliedAt := s.now().Truncate(time.Microsecond)
		updated, err := s.q.MarkWorkerMemoryRequestApplied(ctx, store.MarkWorkerMemoryRequestAppliedParams{
			ID:        req.ID,
			AppliedAt: &appliedAt,
		})
		claimed := false
		switch {
		case err == nil:
			req = updated
			claimed = true
		case isNoRows(err):
			if latest, gErr := s.q.GetWorkerMemoryRequest(ctx, req.ID); gErr == nil {
				req = latest
			}
			if req.AppliedAt == nil {
				applyRes.Applied = false
			}
		default:
			s.log().Warn("could not mark worker memory grant applied", "request", req.ID, "error", err)
		}
		currentText := formatMemorySize(grantedMb)
		if applyRes.CurrentMemoryMb != nil && *applyRes.CurrentMemoryMb > 0 {
			currentText = formatMemorySize(*applyRes.CurrentMemoryMb)
		}
		msg = fmt.Sprintf("Granted %s for %s and applied live (container limit is now %s).",
			formatMemorySize(grantedMb), req.ItemQualifiedID, currentText)
		if claimed {
			workerNotice = formatAppliedMemoryGrantNotice(req, currentText)
		}
	case applyRes.ResizeRequested:
		targetMb := applyRes.TargetMemoryMb
		if targetMb <= 0 {
			targetMb = grantedMb
		}
		if applyRes.CurrentMemoryMb != nil && *applyRes.CurrentMemoryMb > 0 {
			msg = fmt.Sprintf("Granted %s for %s; live resize requested (container limit is currently %s, target %s). Worker will be notified once the new limit is in force.",
				formatMemorySize(grantedMb), req.ItemQualifiedID, formatMemorySize(*applyRes.CurrentMemoryMb), formatMemorySize(targetMb))
		} else {
			msg = fmt.Sprintf("Granted %s for %s; live resize requested (target %s). Worker will be notified once the new limit is in force.",
				formatMemorySize(grantedMb), req.ItemQualifiedID, formatMemorySize(targetMb))
		}
	case applyRes.WaitingForRoom:
		notifiedAt := s.now().Truncate(time.Microsecond)
		updated, err := s.q.MarkWorkerMemoryRequestWaitingForRoom(ctx, store.MarkWorkerMemoryRequestWaitingForRoomParams{
			ID:         req.ID,
			NotifiedAt: &notifiedAt,
		})
		claimed := false
		switch {
		case err == nil:
			req = updated
			claimed = true
		case isNoRows(err):
			if latest, gErr := s.q.GetWorkerMemoryRequest(ctx, req.ID); gErr == nil {
				req = latest
			}
			applyRes.WaitingForRoom = false
			if req.AppliedAt != nil {
				applyRes.Applied = true
			}
		default:
			s.log().Warn("could not mark worker memory grant waiting for room", "request", req.ID, "error", err)
		}
		switch {
		case claimed:
			msg = fmt.Sprintf("Granted %s for %s; waiting for room on the node (%s). Will apply automatically once room frees up.",
				formatMemorySize(grantedMb), req.ItemQualifiedID, applyRes.Reason)
			workerNotice = fmt.Sprintf("(Your memory request for %s was granted (%s), but the node does not have enough free memory right now. Your container will not be restarted; the grant will apply automatically as soon as room frees up.)",
				req.ItemQualifiedID, formatMemorySize(grantedMb))
			if reason != "" {
				workerNotice = strings.TrimSuffix(workerNotice, ")") + " Note: " + reason + ")"
			}
		case req.AppliedAt != nil:
			msg = fmt.Sprintf("Granted %s for %s and applied live.", formatMemorySize(grantedMb), req.ItemQualifiedID)
		default:
			msg = fmt.Sprintf("Granted %s for %s; waiting for room on the node (%s). Will apply automatically once room frees up.",
				formatMemorySize(grantedMb), req.ItemQualifiedID, applyRes.Reason)
		}
	default:
		msg = fmt.Sprintf("Granted %s for %s, but could not grow live (%s). Container was not restarted.",
			formatMemorySize(grantedMb), req.ItemQualifiedID, applyRes.Reason)
		workerNotice = fmt.Sprintf("(Your memory request for %s was granted (%s), but could not be applied live right now: %s. Your container was not restarted.)",
			req.ItemQualifiedID, formatMemorySize(grantedMb), applyRes.Reason)
	}

	if workerNotice != "" {
		if _, err := s.Deliver(ctx, req.AgentID, workerNotice, false, ""); err != nil {
			s.log().Warn("could not notify worker of memory grant", "agent", req.AgentID, "request", req.ID, "error", err)
		}
	}

	return apigen.WorkerMemoryGrantResult{
		Request:         workerMemoryRequestView(req, deref(a.AgentName)),
		Applied:         applyRes.Applied,
		WaitingForRoom:  applyRes.WaitingForRoom,
		CurrentMemoryMb: applyRes.CurrentMemoryMb,
		TargetMemoryMb:  applyRes.TargetMemoryMb,
		Message:         msg,
	}, nil
}

// RefuseWorkerMemoryRequest refuses a PENDING memory request with a reason and notifies the worker (qits-5869).
func (s *Service) RefuseWorkerMemoryRequest(ctx context.Context, id uuid.UUID, reason, by string) (apigen.WorkerMemoryRequest, error) {
	reason = strings.TrimSpace(reason)
	switch {
	case reason == "":
		return apigen.WorkerMemoryRequest{}, badRequest("reason is required")
	case len(reason) > maxMemoryReason:
		return apigen.WorkerMemoryRequest{}, badRequest("reason is too long")
	}

	var req store.WorkerMemoryRequest
	var workerName string
	now := s.now().Truncate(time.Microsecond)

	err := s.tx(ctx, func(q *store.Queries) error {
		locked, err := q.LockWorkerMemoryRequest(ctx, id)
		if isNoRows(err) {
			return notFound("Memory request not found: " + id.String())
		}
		if err != nil {
			return err
		}
		if locked.State != apigen.WorkerMemoryRequestStatePending.String() {
			return conflict(CodeMemoryRequestNotPending, "Memory request "+id.String()+" is "+locked.State+", not PENDING.")
		}
		updated, err := q.RefuseWorkerMemoryRequest(ctx, store.RefuseWorkerMemoryRequestParams{
			ID:             locked.ID,
			DecidedBy:      &by,
			DecidedAt:      &now,
			DecisionReason: &reason,
		})
		if err != nil {
			return err
		}
		req = updated
		if a, err := q.GetAgent(ctx, locked.AgentID); err == nil {
			workerName = deref(a.AgentName)
		}
		return nil
	})
	if err != nil {
		return apigen.WorkerMemoryRequest{}, err
	}

	notice := fmt.Sprintf("(Your memory request for %s (%s) was refused: %s)",
		req.ItemQualifiedID, formatMemorySize(req.RequestedMb), reason)
	if _, err := s.Deliver(ctx, req.AgentID, notice, false, ""); err != nil {
		s.log().Warn("could not notify worker of memory refusal", "agent", req.AgentID, "request", req.ID, "error", err)
	}

	return workerMemoryRequestView(req, workerName), nil
}

// ReleaseWorkerMemory marks matching PENDING/GRANTED requests RELEASED and reconciles memory (qits-5869).
func (s *Service) ReleaseWorkerMemory(ctx context.Context, subject string, isAgentOnly bool, item string, idPtr *uuid.UUID, workerRef string) (apigen.ReleaseWorkerMemoryResult, error) {
	item = strings.TrimSpace(item)
	workerRef = strings.TrimSpace(workerRef)

	var agentID uuid.UUID
	endedReason := "revoked"
	if isAgentOnly {
		w, _, err := s.resolveCallingWorker(ctx, subject)
		if err != nil {
			return apigen.ReleaseWorkerMemoryResult{}, err
		}
		if workerRef != "" {
			other, _, err := s.resolveWorkerByRef(ctx, workerRef)
			if err != nil {
				return apigen.ReleaseWorkerMemoryResult{}, err
			}
			if other.AgentID != w.AgentID {
				return apigen.ReleaseWorkerMemoryResult{}, &lifecycle.Refusal{
					Status:  http.StatusForbidden,
					Message: "A worker may only release its own memory requests.",
				}
			}
		}
		agentID = w.AgentID
		endedReason = "returned by worker"
	} else if workerRef != "" {
		w, _, err := s.resolveWorkerByRef(ctx, workerRef)
		if err != nil {
			return apigen.ReleaseWorkerMemoryResult{}, err
		}
		agentID = w.AgentID
	} else if idPtr != nil {
		req, err := s.q.GetWorkerMemoryRequest(ctx, *idPtr)
		if isNoRows(err) {
			return apigen.ReleaseWorkerMemoryResult{}, notFound("Memory request not found: " + idPtr.String())
		}
		if err != nil {
			return apigen.ReleaseWorkerMemoryResult{}, err
		}
		agentID = req.AgentID
	} else {
		return apigen.ReleaseWorkerMemoryResult{}, badRequest("worker or id is required")
	}

	now := s.now().Truncate(time.Microsecond)
	var released int64
	var err error
	switch {
	case idPtr != nil:
		req, gErr := s.q.GetWorkerMemoryRequest(ctx, *idPtr)
		if isNoRows(gErr) {
			return apigen.ReleaseWorkerMemoryResult{}, notFound("Memory request not found: " + idPtr.String())
		}
		if gErr != nil {
			return apigen.ReleaseWorkerMemoryResult{}, gErr
		}
		if req.AgentID != agentID {
			if isAgentOnly {
				return apigen.ReleaseWorkerMemoryResult{}, &lifecycle.Refusal{
					Status:  http.StatusForbidden,
					Message: "A worker may only release its own memory requests.",
				}
			}
			return apigen.ReleaseWorkerMemoryResult{}, notFound("Memory request not found for worker: " + idPtr.String())
		}
		released, err = s.q.ReleaseWorkerMemoryRequestByID(ctx, store.ReleaseWorkerMemoryRequestByIDParams{
			ID:          *idPtr,
			EndedAt:     &now,
			EndedReason: &endedReason,
		})
	case item != "":
		released, err = s.q.ReleaseWorkerMemoryRequestsByAgentAndItem(ctx, store.ReleaseWorkerMemoryRequestsByAgentAndItemParams{
			AgentID:         agentID,
			ItemEntityID:    item,
			ItemQualifiedID: item,
			EndedAt:         &now,
			EndedReason:     &endedReason,
		})
	default:
		released, err = s.q.ReleaseAllWorkerMemoryRequestsByAgent(ctx, store.ReleaseAllWorkerMemoryRequestsByAgentParams{
			AgentID:     agentID,
			EndedAt:     &now,
			EndedReason: &endedReason,
		})
	}
	if err != nil {
		return apigen.ReleaseWorkerMemoryResult{}, err
	}

	if released > 0 {
		s.reconcileWorkerMemoryForAgent(ctx, agentID)
	}

	msg := "No active or pending memory request matched."
	if released == 1 {
		msg = "Released 1 memory request; container memory target reconciled."
	} else if released > 1 {
		msg = fmt.Sprintf("Released %d memory requests; container memory target reconciled.", released)
	}
	return apigen.ReleaseWorkerMemoryResult{
		Released: int32(released),
		Message:  msg,
	}, nil
}

// NotifyMemoryGrantApplied delivers a one-time notice when a granted memory resize is now in force (qits-5869, qits-6148).
func (s *Service) NotifyMemoryGrantApplied(ctx context.Context, req store.WorkerMemoryRequest, effectiveMb int) {
	granted := int32(effectiveMb)
	if req.GrantedMb != nil {
		granted = *req.GrantedMb
	}
	currentText := formatMemorySize(int32(effectiveMb))
	var notice string
	if req.RoomNotifiedAt != nil {
		notice = fmt.Sprintf("(Room freed up on your node: your memory grant of %s for %s is now in force — container limit is now %s.)",
			formatMemorySize(granted), req.ItemQualifiedID, currentText)
	} else {
		notice = formatAppliedMemoryGrantNotice(req, currentText)
	}
	if _, err := s.Deliver(ctx, req.AgentID, notice, false, ""); err != nil {
		s.log().Warn("could not notify worker that memory grant was applied", "agent", req.AgentID, "request", req.ID, "error", err)
	}
}

func formatAppliedMemoryGrantNotice(req store.WorkerMemoryRequest, currentText string) string {
	grantedMb := req.RequestedMb
	if req.GrantedMb != nil {
		grantedMb = *req.GrantedMb
	}
	notice := fmt.Sprintf("(Your memory request for %s was granted: %s, applied live — container limit is now %s. It ends automatically when %s finishes, or sooner if you run `qits workers memory release --item %s`.)",
		req.ItemQualifiedID, formatMemorySize(grantedMb), currentText, req.ItemQualifiedID, req.ItemQualifiedID)
	if reason := strings.TrimSpace(deref(req.DecisionReason)); reason != "" {
		notice = strings.TrimSuffix(notice, ")") + " Note: " + reason + ")"
	}
	return notice
}

// endWorkerMemoryForItem marks PENDING/GRANTED memory requests for (agentID, item) as ENDED.
func (s *Service) endWorkerMemoryForItem(ctx context.Context, agentID uuid.UUID, item workids.Ref, reason string) bool {
	now := s.now().Truncate(time.Microsecond)
	n, err := s.q.EndWorkerMemoryRequestsByAgentAndItem(ctx, store.EndWorkerMemoryRequestsByAgentAndItemParams{
		AgentID:         agentID,
		ItemEntityID:    cmp.Or(item.WorkID, item.QualifiedID),
		ItemQualifiedID: item.QualifiedID,
		EndedAt:         &now,
		EndedReason:     &reason,
	})
	if err != nil {
		s.log().Warn("could not end worker memory requests for item", "agent", agentID, "item", item, "reason", reason, "error", err)
		return false
	}
	return n > 0
}

// endWorkerMemoryForAgent marks all remaining PENDING/GRANTED memory requests for a worker as ENDED.
func (s *Service) endWorkerMemoryForAgent(ctx context.Context, agentID uuid.UUID, reason string) bool {
	now := s.now().Truncate(time.Microsecond)
	n, err := s.q.EndWorkerMemoryRequestsByAgent(ctx, store.EndWorkerMemoryRequestsByAgentParams{
		AgentID:     agentID,
		EndedAt:     &now,
		EndedReason: &reason,
	})
	if err != nil {
		s.log().Warn("could not end worker memory requests for worker", "agent", agentID, "reason", reason, "error", err)
		return false
	}
	return n > 0
}

// reconcileWorkerMemoryAgainstItems ends any PENDING/GRANTED memory requests whose item is no longer
// an open non-(VERIFIED/DONE/DROPPED/RESOLVED/OBSOLETE) held item for the worker (qits-5869).
func (s *Service) reconcileWorkerMemoryAgainstItems(ctx context.Context, agentID uuid.UUID, items []WorkItem, refs []workids.Ref) (bool, error) {
	openReqs, err := s.q.ListOpenWorkerMemoryRequestsByAgent(ctx, agentID)
	if err != nil || len(openReqs) == 0 {
		return false, err
	}
	now := s.now().Truncate(time.Microsecond)
	endedReason := "item no longer open"
	endedAny := false
	for _, req := range openReqs {
		reqRef := workids.RefOf(req.ItemEntityID, req.ItemQualifiedID)
		stillOpen := false
		for i, item := range items {
			if isTerminalForMemory(item.Status) {
				continue
			}
			if refs[i].Is(reqRef) || strings.EqualFold(strings.TrimSpace(item.QualifiedID), strings.TrimSpace(req.ItemQualifiedID)) {
				stillOpen = true
				break
			}
		}
		if !stillOpen {
			n, err := s.q.EndWorkerMemoryRequestByID(ctx, store.EndWorkerMemoryRequestByIDParams{
				ID:          req.ID,
				EndedAt:     &now,
				EndedReason: &endedReason,
			})
			if err != nil {
				return endedAny, err
			}
			if n > 0 {
				endedAny = true
			}
		}
	}
	return endedAny, nil
}
