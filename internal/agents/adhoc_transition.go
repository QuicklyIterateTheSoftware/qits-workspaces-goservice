package agents

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ad-hoc agent harness transitions and handover-only decommissions (qits-5989, qits-5991).
//
// An ad-hoc agent transitions by:
//  1. Recording a HANDOVER row in agent_transition and sending a structured handover prompt.
//  2. Waiting for the handover turn to finish and worktrees to be clean (reusing mayDiscard).
//  3. Extracting the agent's final assistant message from transcripthost and persisting it in Postgres.
//  4. If target_harness is set, spawning the replacement ad-hoc agent in the same running workspace
//     with the persisted handover seeded in PendingText before removing the old agent.
//  5. Removing the old agent (keeping the workspace alive if a replacement exists, or tearing it down
//     when handover-only and last in the workspace).

const (
	// CodeAdhocSameHarness refuses a transition whose target harness equals the agent's current harness.
	CodeAdhocSameHarness = "ADHOC_SAME_HARNESS"
	// CodeAdhocSameBearer refuses a transition whose target bearer equals the agent's current bearer.
	CodeAdhocSameBearer = "ADHOC_SAME_BEARER"
	// CodeAdhocCannotTransition refuses a transition when the agent is stopped, waits for quota, or is already closing.
	CodeAdhocCannotTransition = "ADHOC_CANNOT_TRANSITION"
)

const (
	beingTransitionedText = "The agent's transition has already reached replacement; it cannot be cancelled now."
	transitionCalledOff   = "The transition is called off: you stay. Discard nothing more for it, and go on as before."

	transitionTargetBearerAdmin  = "bearer:ADMIN"
	transitionTargetBearerNormal = "bearer:NORMAL"
)

var canonicalAdhocHarnesses = []apigen.AgentHarness{
	apigen.AgentHarnessClaude,
	apigen.AgentHarnessAgy,
}

// TransitionTargetRequest describes the caller's requested transition target.
// The zero value requests a handover-only decommission (no replacement agent).
type TransitionTargetRequest struct {
	Kind    apigen.TransitionTargetKind
	Harness string
	Admin   bool
}

// IsDecommission reports whether the request asks for handover-only decommission without replacement.
func (r TransitionTargetRequest) IsDecommission() bool {
	return r.Kind.IsZero()
}

// HarnessTransitionTarget builds a TransitionTargetRequest switching to harness.
func HarnessTransitionTarget(harness string) TransitionTargetRequest {
	return TransitionTargetRequest{
		Kind:    apigen.TransitionTargetKindHarness,
		Harness: harness,
	}
}

// BearerTransitionTarget builds a TransitionTargetRequest switching bearer permissions to admin or normal.
func BearerTransitionTarget(admin bool) TransitionTargetRequest {
	return TransitionTargetRequest{
		Kind:  apigen.TransitionTargetKindBearer,
		Admin: admin,
	}
}

// ParseTransitionTarget parses an opaque target id from GET .../transition/targets.
func ParseTransitionTarget(raw string) (TransitionTargetRequest, error) {
	raw = strings.TrimSpace(raw)
	if h, ok := strings.CutPrefix(raw, "harness:"); ok {
		parsed, err := apigen.ParseAgentHarness(h)
		if err != nil {
			return TransitionTargetRequest{}, errors.New("Unknown transition target: " + cut(raw, 40))
		}
		return HarnessTransitionTarget(parsed.String()), nil
	}
	switch raw {
	case transitionTargetBearerAdmin:
		return BearerTransitionTarget(true), nil
	case transitionTargetBearerNormal:
		return BearerTransitionTarget(false), nil
	default:
		return TransitionTargetRequest{}, errors.New("Unknown transition target: " + cut(raw, 40))
	}
}

func harnessTargetID(harness string) string {
	return "harness:" + harness
}

func harnessTargetLabel(harness string) string {
	switch harness {
	case apigen.AgentHarnessClaude.String():
		return "Claude Code"
	case apigen.AgentHarnessAgy.String():
		return "Antigravity"
	default:
		return harness
	}
}

func harnessTargetDescription(harness string) string {
	return "Switch coding-agent harness to " + harnessTargetLabel(harness)
}

func bearerTargetID(admin bool) string {
	if admin {
		return transitionTargetBearerAdmin
	}
	return transitionTargetBearerNormal
}

func bearerTargetLabel(admin bool) string {
	if admin {
		return "Admin"
	}
	return "Normal"
}

func bearerTargetDescription(admin bool) string {
	if admin {
		return "Switch bearer permissions to Admin (qits:admin-agent)"
	}
	return "Switch bearer permissions to Normal (qits:agent)"
}

type resolvedTransitionTarget struct {
	TargetHarness *string
	TargetAdmin   *bool
	TargetID      *string
	TargetLabel   *string
	TargetKind    *string
}

func resolvedHarnessTarget(harness string, admin bool) resolvedTransitionTarget {
	return resolvedTransitionTarget{
		TargetHarness: ptr(harness),
		TargetAdmin:   ptr(admin),
		TargetID:      ptr(harnessTargetID(harness)),
		TargetLabel:   ptr(harnessTargetLabel(harness)),
		TargetKind:    ptr(apigen.TransitionTargetKindHarness.String()),
	}
}

func resolvedBearerTarget(currentHarness string, targetAdmin bool) resolvedTransitionTarget {
	return resolvedTransitionTarget{
		TargetHarness: ptr(currentHarness),
		TargetAdmin:   ptr(targetAdmin),
		TargetID:      ptr(bearerTargetID(targetAdmin)),
		TargetLabel:   ptr(bearerTargetLabel(targetAdmin)),
		TargetKind:    ptr(apigen.TransitionTargetKindBearer.String()),
	}
}

func harnessAvailableOnDaemon(caps []apigen.HarnessCapabilities, harness string) bool {
	if len(caps) == 0 {
		return true
	}
	for _, c := range caps {
		if c.Harness.String() == harness {
			return c.Authenticated && !c.ProbeFailed
		}
	}
	return false
}

// adhocHandoverPrompt instructs the ad-hoc agent to push/clean its worktrees and emit a structured handover.
func adhocHandoverPrompt(branch string, targetHarness *string, targetAdmin *bool, currentHarness string, currentAdmin bool, reason string) string {
	var b strings.Builder
	if targetHarness != nil && *targetHarness != "" {
		switch {
		case *targetHarness != currentHarness:
			b.WriteString("You are transitioning to a new agent on ")
			b.WriteString(*targetHarness)
			b.WriteString(" in this same workspace.")
		case targetAdmin != nil && *targetAdmin != currentAdmin:
			if *targetAdmin {
				b.WriteString("You are transitioning to a new Admin agent (qits:admin-agent) on ")
			} else {
				b.WriteString("You are transitioning to a new Normal agent (qits:agent) on ")
			}
			b.WriteString(*targetHarness)
			b.WriteString(" in this same workspace.")
		default:
			b.WriteString("You are transitioning to a new agent on ")
			b.WriteString(*targetHarness)
			b.WriteString(" in this same workspace.")
		}
	} else {
		b.WriteString("You are being handed over and decommissioned (no replacement harness is available right now).")
	}
	if r := strings.TrimSpace(reason); r != "" {
		b.WriteString(" Reason: ")
		b.WriteString(cut(r, 500))
		b.WriteString(".")
	}
	b.WriteString(" Start nothing new. First push everything you want to keep: commit and push uncommitted changes and unpushed commits to their work-item branch or ")
	b.WriteString(branch)
	b.WriteString("-<topic>, and discard anything unneeded (untracked local files inside your agent directory will not survive replacement, so push or include anything needed in your handover). Update any work items assigned to you (`qits work list --assigned-to-me`). End any background processes or subagents. Then output a concise, structured handover as your final response covering: (1) current task and state, (2) branches and commits, (3) open work items and waits, and (4) immediate next steps.")
	if targetHarness != nil && *targetHarness != "" {
		b.WriteString(" Your final response will be passed directly to the replacement agent.")
	} else {
		b.WriteString(" Your final response will be preserved for your leader.")
	}
	if currentHarness == apigen.AgentHarnessAgy.String() {
		b.WriteString(agyCancelGoalHint)
	}
	return b.String()
}

// adhocReplacementHandover builds the PendingText seeded into a replacement ad-hoc agent.
func adhocReplacementHandover(oldName string, oldID uuid.UUID, oldHarness string, oldAdmin, targetAdmin bool, oldSessionID, handover string) string {
	bearerNote := ""
	if oldAdmin != targetAdmin {
		if targetAdmin {
			bearerNote = ", bearer change: Normal -> Admin"
		} else {
			bearerNote = ", bearer change: Admin -> Normal"
		}
	}
	header := "You are replacing ad-hoc agent " + oldName + " (" + oldHarness + ", id " + oldID.String() + bearerNote + ") in this workspace."
	transcriptHint := ""
	if oldSessionID != "" {
		transcriptHint = " If you need more context, read its full transcript with `qits agents transcript " + oldID.String() + " " + oldSessionID + "`."
	}
	if strings.TrimSpace(handover) == "" {
		return header + " No handover summary was captured from its transcript; inspect your branches and `qits work list --assigned-to-me` to pick up where it left off." + transcriptHint
	}
	return header + transcriptHint + " Here is its handover:\n\n" + handover
}

func transitionActive(tr store.AgentTransition) bool {
	return tr.Status == apigen.AgentTransitionStatusHandover.String() || tr.Status == apigen.AgentTransitionStatusReplacing.String()
}

func transitionView(tr *store.AgentTransition) *apigen.AgentTransition {
	if tr == nil {
		return nil
	}
	v := &apigen.AgentTransition{
		Status:        enum.Of(apigen.ParseAgentTransitionStatus, tr.Status),
		RequestedAt:   tr.RequestedAt,
		RequestedBy:   tr.RequestedBy,
		Reason:        deref(tr.Reason),
		Automatic:     tr.Automatic,
		Handover:      deref(tr.HandoverText),
		HandoverAt:    tr.HandoverAt,
		FailureReason: deref(tr.FailureReason),
		CompletedAt:   tr.CompletedAt,
	}
	if tr.TargetHarness != nil {
		v.TargetHarness = enum.Of(apigen.ParseAgentHarness, *tr.TargetHarness)
	}
	if tr.TargetID != nil && *tr.TargetID != "" {
		v.TargetID = *tr.TargetID
	} else if tr.TargetHarness != nil && *tr.TargetHarness != "" {
		v.TargetID = harnessTargetID(*tr.TargetHarness)
	}
	if tr.TargetLabel != nil && *tr.TargetLabel != "" {
		v.TargetLabel = *tr.TargetLabel
	} else if tr.TargetHarness != nil && *tr.TargetHarness != "" {
		v.TargetLabel = harnessTargetLabel(*tr.TargetHarness)
	}
	if tr.TargetKind != nil && *tr.TargetKind != "" {
		v.TargetKind = enum.Of(apigen.ParseTransitionTargetKind, *tr.TargetKind)
	} else if tr.TargetHarness != nil && *tr.TargetHarness != "" {
		v.TargetKind = apigen.TransitionTargetKindHarness
	}
	if tr.TargetAdmin != nil {
		v.TargetAdmin = ptr(*tr.TargetAdmin)
	}
	if tr.ReplacementAgentID != nil {
		v.ReplacementAgentID = tr.ReplacementAgentID.String()
	}
	return v
}

func transitionGoesOnTx(ctx context.Context, q *store.Queries, id uuid.UUID) (bool, error) {
	tr, err := q.GetAgentTransition(ctx, id)
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return transitionActive(tr), nil
}

func claimedForTransitionTx(ctx context.Context, q *store.Queries, id uuid.UUID) (bool, error) {
	tr, err := q.GetAgentTransition(ctx, id)
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return tr.Status == apigen.AgentTransitionStatusReplacing.String() || tr.ClaimedAt != nil && transitionActive(tr), nil
}

// ListAdhocTransitionTargets returns the ordered list of currently valid harness and bearer
// transition targets for an ad-hoc agent, or an empty slice when non-transitionable.
func (s *Service) ListAdhocTransitionTargets(ctx context.Context, caller AdhocCaller, claims *auth.Claims, ref string) ([]apigen.AgentTransitionTarget, error) {
	a, w, err := s.ownAdhoc(ctx, caller, ref)
	if err != nil {
		return nil, err
	}
	empty := []apigen.AgentTransitionTarget{}
	if caller.agent == a.ID {
		return empty, nil
	}
	if a.RunState != apigen.AgentRunStateRunning.String() || !liveRuntime(w) || cannotResolve(a) != "" {
		return empty, nil
	}
	if claimedForRemoval(a) || removalGoesOn(a) {
		return empty, nil
	}
	if tr, err := s.q.GetAgentTransition(ctx, a.ID); err == nil && transitionActive(tr) {
		return empty, nil
	} else if err != nil && !isNoRows(err) {
		return nil, err
	}
	if a.AdminAgent && MayUseAdmin(true, claims) != nil {
		return empty, nil
	}

	var caps []apigen.HarnessCapabilities
	if s.daemonLive(w.ID) {
		if got, ok := s.availableHarnessesOn(ctx, w.ID); ok && len(got) > 0 {
			caps = got
		}
	}

	targets := make([]apigen.AgentTransitionTarget, 0, len(canonicalAdhocHarnesses)+1)
	for _, h := range canonicalAdhocHarnesses {
		name := h.String()
		if name == a.Harness {
			continue
		}
		if h == apigen.AgentHarnessAgy && s.AgyTermsAccepted != nil && !s.AgyTermsAccepted(ctx) {
			continue
		}
		if !harnessAvailableOnDaemon(caps, name) {
			continue
		}
		targets = append(targets, apigen.AgentTransitionTarget{
			ID:          harnessTargetID(name),
			Label:       harnessTargetLabel(name),
			Kind:        apigen.TransitionTargetKindHarness,
			Description: harnessTargetDescription(name),
		})
	}

	if !isNodeHome(w) {
		if !a.AdminAgent {
			if !caller.isAgent() && claims != nil && claims.HasRole(auth.RoleAdmin) {
				targets = append(targets, apigen.AgentTransitionTarget{
					ID:          bearerTargetID(true),
					Label:       bearerTargetLabel(true),
					Kind:        apigen.TransitionTargetKindBearer,
					Description: bearerTargetDescription(true),
				})
			}
		} else {
			targets = append(targets, apigen.AgentTransitionTarget{
				ID:          bearerTargetID(false),
				Label:       bearerTargetLabel(false),
				Kind:        apigen.TransitionTargetKindBearer,
				Description: bearerTargetDescription(false),
			})
		}
	}
	return targets, nil
}

// TransitionAdhoc starts a harness or bearer transition (when req is non-empty) or a handover-only
// decommission (when req.IsDecommission()) for an ad-hoc agent.
func (s *Service) TransitionAdhoc(ctx context.Context, caller AdhocCaller, claims *auth.Claims, ref string, req TransitionTargetRequest, reason, by string) (AdhocAgent, error) {
	s.adhocLock.Lock()
	defer s.adhocLock.Unlock()
	a, w, err := s.ownAdhoc(ctx, caller, ref)
	if err != nil {
		return AdhocAgent{}, err
	}
	if err := notItself(caller, a, "transition"); err != nil {
		return AdhocAgent{}, err
	}
	var target resolvedTransitionTarget
	if !req.IsDecommission() {
		switch req.Kind {
		case apigen.TransitionTargetKindHarness:
			h, err := apigen.ParseAgentHarness(req.Harness)
			if err != nil {
				return AdhocAgent{}, &lifecycle.Refusal{Status: http.StatusBadRequest, Code: "INVALID_ARGUMENT", Message: "Unknown harness: " + cut(req.Harness, 40)}
			}
			target = resolvedHarnessTarget(h.String(), a.AdminAgent)
		case apigen.TransitionTargetKindBearer:
			target = resolvedBearerTarget(a.Harness, req.Admin)
		default:
			return AdhocAgent{}, &lifecycle.Refusal{Status: http.StatusBadRequest, Code: "INVALID_ARGUMENT", Message: "Unknown transition target kind."}
		}
		if err := MayUseAdmin(a.AdminAgent, claims); err != nil {
			return AdhocAgent{}, err
		}
		if isNodeHome(w) && target.TargetAdmin != nil && *target.TargetAdmin {
			return AdhocAgent{}, &lifecycle.Refusal{
				Status:  http.StatusForbidden,
				Code:    CodeAdhocAdminOnly,
				Message: "Node-hosted ad-hoc agents cannot be admin agents.",
			}
		}
		if !a.AdminAgent && target.TargetAdmin != nil && *target.TargetAdmin {
			if caller.isAgent() || claims == nil || !claims.HasRole(auth.RoleAdmin) {
				return AdhocAgent{}, &lifecycle.Refusal{
					Status:  http.StatusForbidden,
					Code:    CodeAdhocAdminOnly,
					Message: "Only a person with qits:admin may escalate an ad-hoc agent to an admin agent.",
				}
			}
		}
		if err := needsNoLease(caller, w); err != nil {
			return AdhocAgent{}, err
		}
	}
	if err := s.startAdhocTransition(ctx, a, w, target, reason, by, false); err != nil {
		return AdhocAgent{}, err
	}
	return s.adhocByID(ctx, a.ID)
}

// startAdhocTransition validates and initiates a transition on a running ad-hoc agent. Caller holds adhocLock.
func (s *Service) startAdhocTransition(ctx context.Context, a store.AgentWorktree, w store.Workspace, target resolvedTransitionTarget, reason, by string, automatic bool) error {
	if claimedForRemoval(a) {
		return conflict(CodeRemoved, beingRemovedText)
	}
	if removalGoesOn(a) {
		return conflict(CodeAdhocCannotTransition, "The agent is already resolving a removal.")
	}
	if target.TargetKind != nil {
		switch *target.TargetKind {
		case apigen.TransitionTargetKindHarness.String():
			if target.TargetHarness != nil && *target.TargetHarness == a.Harness && (target.TargetAdmin == nil || *target.TargetAdmin == a.AdminAgent) {
				return conflict(CodeAdhocSameHarness, "The agent already runs on "+a.Harness+".")
			}
		case apigen.TransitionTargetKindBearer.String():
			if target.TargetAdmin != nil && *target.TargetAdmin == a.AdminAgent {
				if a.AdminAgent {
					return conflict(CodeAdhocSameBearer, "The agent already runs as an admin agent.")
				}
				return conflict(CodeAdhocSameBearer, "The agent already runs as a normal agent.")
			}
		}
	} else if target.TargetHarness != nil && *target.TargetHarness == a.Harness && (target.TargetAdmin == nil || *target.TargetAdmin == a.AdminAgent) {
		return conflict(CodeAdhocSameHarness, "The agent already runs on "+a.Harness+".")
	}
	if a.RunState != apigen.AgentRunStateRunning.String() || !liveRuntime(w) {
		return conflict(CodeAdhocCannotTransition, "The agent must be running in an active workspace to transition.")
	}
	if why := cannotResolve(a); why != "" {
		return conflict(CodeAdhocCannotTransition, "The agent cannot transition right now: "+why+".")
	}
	if target.TargetHarness != nil && *target.TargetHarness != a.Harness {
		if *target.TargetHarness == apigen.AgentHarnessAgy.String() && s.AgyTermsAccepted != nil && !s.AgyTermsAccepted(ctx) {
			return conflict(CodeAdhocCannotTransition, "Antigravity terms have not been accepted.")
		}
		if s.daemonLive(w.ID) {
			if caps, ok := s.availableHarnessesOn(ctx, w.ID); ok && len(caps) > 0 && !harnessAvailableOnDaemon(caps, *target.TargetHarness) {
				return conflict(CodeAdhocCannotTransition, "Target harness "+*target.TargetHarness+" is not available on this workspace's daemon.")
			}
		}
	}
	prompt := notify.WrapNotification(adhocHandoverPrompt(deref(a.WrapperBranch), target.TargetHarness, target.TargetAdmin, a.Harness, a.AdminAgent, reason))
	now := s.now().Truncate(time.Microsecond)
	if err := s.tx(ctx, func(q *store.Queries) error {
		row, err := lockedLive(ctx, q, a.ID)
		if err != nil {
			return err
		}
		if claimedForRemoval(row) {
			return conflict(CodeRemoved, beingRemovedText)
		}
		if removalGoesOn(row) {
			return conflict(CodeAdhocCannotTransition, "The agent is already resolving a removal.")
		}
		existing, err := q.LockAgentTransition(ctx, row.ID)
		if err != nil && !isNoRows(err) {
			return err
		}
		if err == nil && transitionActive(existing) {
			return conflict(CodeAdhocCannotTransition, "A transition is already in progress for this agent.")
		}
		s.appendTurn(&row, prompt, false)
		if err := update(ctx, q, row); err != nil {
			return err
		}
		_, err = q.UpsertAgentTransition(ctx, store.UpsertAgentTransitionParams{
			SourceAgentID: row.ID,
			TargetHarness: target.TargetHarness,
			TargetAdmin:   target.TargetAdmin,
			TargetID:      target.TargetID,
			TargetLabel:   target.TargetLabel,
			TargetKind:    target.TargetKind,
			RequestedBy:   by,
			Reason:        trimmed(&reason),
			Automatic:     automatic,
			Prompt:        prompt,
			RequestedAt:   now,
			SeenAt:        s.lastFrameAt(row),
		})
		return err
	}); err != nil {
		return err
	}
	s.clearTransitionState(a.ID)
	action := "asked for a handover-only decommission"
	if target.TargetID != nil && *target.TargetID != "" {
		action = "asked to transition to " + *target.TargetID
	} else if target.TargetHarness != nil {
		action = "asked to transition to " + *target.TargetHarness
	}
	s.audit(a, action, by, a.RunState, a.RunState)
	s.settled(ctx, a)
	s.Kick()
	return nil
}

// CancelAdhocTransition cancels an in-progress HANDOVER transition for an ad-hoc agent.
func (s *Service) CancelAdhocTransition(ctx context.Context, caller AdhocCaller, ref string) (AdhocAgent, error) {
	s.adhocLock.Lock()
	defer s.adhocLock.Unlock()
	a, _, err := s.ownAdhoc(ctx, caller, ref)
	if err != nil {
		return AdhocAgent{}, err
	}
	if err := notItself(caller, a, "cancel the transition of"); err != nil {
		return AdhocAgent{}, err
	}
	if err := s.cancelTransition(ctx, a.ID, true); err != nil {
		return AdhocAgent{}, err
	}
	s.Kick()
	return s.adhocByID(ctx, a.ID)
}

// cancelTransition cancels a HANDOVER transition on agent id. Idempotent when none is active.
// Returns 409 CodeRemoved if replacement has already begun.
func (s *Service) cancelTransition(ctx context.Context, id uuid.UUID, tell bool) error {
	var a store.AgentWorktree
	cancelled := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || row.State != apigen.AgentStateActive.String() {
			return err
		}
		tr, err := q.LockAgentTransition(ctx, id)
		if isNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !transitionActive(tr) {
			return nil
		}
		if tr.Status == apigen.AgentTransitionStatusReplacing.String() || tr.ClaimedAt != nil {
			return conflict(CodeRemoved, beingTransitionedText)
		}
		s.stopTransitioning(&row, tr.Prompt, tell && !halted(row))
		if err := update(ctx, q, row); err != nil {
			return err
		}
		a, cancelled = row, true
		return q.CancelAgentTransition(ctx, store.CancelAgentTransitionParams{
			CompletedAt:   ptr(s.now().Truncate(time.Microsecond)),
			SourceAgentID: id,
		})
	})
	if err != nil || !cancelled {
		return err
	}
	s.clearTransitionState(id)
	s.log().Info("an ad-hoc agent transition was cancelled", "agent", id)
	s.settled(ctx, a)
	return nil
}

func (s *Service) stopTransitioning(a *store.AgentWorktree, prompt string, tell bool) {
	if prompt == "" {
		return
	}
	unheard := strings.Contains(deref(a.PendingText), prompt)
	if withdrawn := unheard && withdrawText(a, prompt); !withdrawn && (unheard || tell) {
		s.appendTurn(a, notify.WrapNotification(transitionCalledOff), false)
	}
}

func withdrawText(a *store.AgentWorktree, prompt string) bool {
	if saidStands(*a) && a.SaidAt != nil && !halted(*a) && strings.Contains(*a.SaidText, prompt) {
		return false
	}
	text := deref(a.PendingText)
	for _, with := range []string{"\n\n" + prompt, prompt + "\n\n", prompt} {
		if before, after, ok := strings.Cut(text, with); ok {
			text = before + after
			break
		}
	}
	if a.PendingText = nil; text != "" {
		a.PendingText = &text
	}
	if !saidStands(*a) {
		clearSaid(a)
	}
	return true
}

// noteTransitionTurn updates the handover turn progress on an activity frame.
func (s *Service) noteTransitionTurn(ctx context.Context, q *store.Queries, a *store.AgentWorktree, awaiting *bool, when time.Time) error {
	if !isAdhoc(*a) {
		return nil
	}
	tr, err := q.GetAgentTransition(ctx, a.ID)
	if isNoRows(err) || err != nil || tr.Status != apigen.AgentTransitionStatusHandover.String() {
		if isNoRows(err) {
			return nil
		}
		return err
	}
	if tr.HeardAt == nil && !strings.Contains(deref(a.PendingText), tr.Prompt) {
		tr.HeardAt = ptr(s.now())
	}
	switch repeated := tr.SeenAt != nil && !when.After(*tr.SeenAt); {
	case awaiting == nil:
	case !*awaiting || s.dialogOpen(*a):
		s.transitionAnswers(a.ID)
		tr.IdleAt = nil
	case !repeated:
		tr.IdleAt, tr.SeenAt = ptr(s.now()), &when
	}
	return q.SetAgentTransitionTurn(ctx, store.SetAgentTransitionTurnParams{
		HeardAt:       tr.HeardAt,
		IdleAt:        tr.IdleAt,
		SeenAt:        tr.SeenAt,
		SourceAgentID: a.ID,
	})
}

// noteTransitionHeard updates the handover turn progress when the agent takes a message.
func (s *Service) noteTransitionHeard(ctx context.Context, q *store.Queries, a *store.AgentWorktree, ended bool) error {
	if !isAdhoc(*a) {
		return nil
	}
	tr, err := q.GetAgentTransition(ctx, a.ID)
	if isNoRows(err) || err != nil || tr.Status != apigen.AgentTransitionStatusHandover.String() {
		if isNoRows(err) {
			return nil
		}
		return err
	}
	if tr.HeardAt == nil && !strings.Contains(deref(a.PendingText), tr.Prompt) {
		tr.HeardAt = ptr(s.now())
	}
	s.transitionAnswers(a.ID)
	if !ended {
		tr.IdleAt = nil
	}
	return q.SetAgentTransitionTurn(ctx, store.SetAgentTransitionTurnParams{
		HeardAt:       tr.HeardAt,
		IdleAt:        tr.IdleAt,
		SeenAt:        tr.SeenAt,
		SourceAgentID: a.ID,
	})
}

// resolveTransitions advances every active ad-hoc transition by one step. Caller holds adhocLock.
func (s *Service) resolveTransitions(ctx context.Context) {
	rows, err := s.q.ListActiveAgentTransitions(ctx)
	if err != nil {
		s.warn("ad-hoc transitions", err)
		return
	}
	s.mu.Lock()
	for id := range s.transitionAway {
		if !slices.ContainsFunc(rows, func(tr store.AgentTransition) bool { return tr.SourceAgentID == id }) {
			delete(s.transitionAway, id)
		}
	}
	for id := range s.transitionNudged {
		if !slices.ContainsFunc(rows, func(tr store.AgentTransition) bool { return tr.SourceAgentID == id }) {
			delete(s.transitionNudged, id)
		}
	}
	for id, st := range s.transitionSettle {
		if !slices.ContainsFunc(rows, func(tr store.AgentTransition) bool { return tr.SourceAgentID == id }) {
			if st.timer != nil {
				st.timer.Stop()
			}
			delete(s.transitionSettle, id)
		}
	}
	s.mu.Unlock()
	for _, tr := range rows {
		s.warn("ad-hoc transition", s.resolveTransition(ctx, tr))
	}
}

func (s *Service) resolveTransition(ctx context.Context, tr store.AgentTransition) error {
	now := s.now()
	a, found, err := s.getAgent(ctx, tr.SourceAgentID)
	if err != nil {
		return err
	}
	if !found || a.State == apigen.AgentStateRemoved.String() {
		if tr.Status == apigen.AgentTransitionStatusReplacing.String() && (tr.TargetHarness == nil || tr.ReplacementAgentID != nil) {
			return s.q.CompleteAgentTransition(ctx, store.CompleteAgentTransitionParams{
				CompletedAt:   ptr(now.Truncate(time.Microsecond)),
				SourceAgentID: tr.SourceAgentID,
			})
		}
		return s.failTransition(ctx, tr.SourceAgentID, "the agent was removed before transition completed")
	}
	if tr.Status == apigen.AgentTransitionStatusReplacing.String() {
		return s.finishTransition(ctx, a, tr)
	}
	// HANDOVER state: wait for handover turn to finish and worktrees to be clean.
	if a.RunState != apigen.AgentRunStateRunning.String() {
		return s.failTransition(ctx, a.ID, "it was stopped before handover finished")
	}
	if why := cannotResolve(a); why != "" {
		return s.failTransition(ctx, a.ID, why)
	}
	if a.WorkspaceID == nil {
		return s.failTransition(ctx, a.ID, "its workspace is gone")
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil || s.heldForReplace(w) {
		return err
	}
	if w == nil || !s.daemonLive(w.ID) || !s.isStarted(a.ID) {
		if why := s.transitionAwayTooLong(a.ID, now, "its workspace's daemon does not answer"); why != "" {
			return s.failTransition(ctx, a.ID, why)
		}
		return nil
	}
	state, known := s.activity.stateOf(a)
	works := known && state == apigen.AgentActivityStateBusy.String()
	switch {
	case s.dialogOpen(a):
		if why := s.transitionAwayTooLong(a.ID, now, "a dialog in its terminal waits for an answer"); why != "" {
			return s.failTransition(ctx, a.ID, why)
		}
		return nil
	case works:
		s.transitionAnswers(a.ID)
		return nil
	case a.PendingText != nil:
		if why := s.transitionNotHearing(a, tr, now); why != "" {
			return s.failTransition(ctx, a.ID, why)
		}
		if why := s.transitionAwayTooLong(a.ID, now, "it did not take the handover prompt in time"); why != "" {
			return s.failTransition(ctx, a.ID, why)
		}
		return nil
	case !known:
		if why := s.transitionAwayTooLong(a.ID, now, "nothing is heard of what its harness does"); why != "" {
			return s.failTransition(ctx, a.ID, why)
		}
		return nil
	case tr.IdleAt == nil && s.activity.workOf(a) == lifecycle.WorkBackground:
		if why := s.transitionAwayTooLong(a.ID, now, stillRuns); why != "" {
			return s.failTransition(ctx, a.ID, why)
		}
		return nil
	case tr.IdleAt == nil:
		if why := s.transitionAwayTooLong(a.ID, now, "it was asked for a handover, but no end of a turn on it was reported"); why != "" {
			return s.failTransition(ctx, a.ID, why)
		}
		return nil
	}
	var wholeOverride *bool
	if tr.TargetHarness != nil {
		// An in-place harness transition spawns the replacement in this same workspace,
		// so only the departing agent's own worktree is removed — never check base clones
		// or sibling directories outside it (qits-6030).
		wholeOverride = ptr(false)
	}
	answer, err := s.mayDiscardWithScope(ctx, a, false, wholeOverride)
	if err != nil {
		r, ok := lifecycle.AsRefusal(err)
		switch {
		case !ok || r.Status != http.StatusConflict:
			return err
		case r.Code == CodeLeftoverWork:
			left := listed(answer.check, mostKept, keptLength)
			nudged, err := s.nudgeTransitionLeftover(ctx, a.ID, tr, left)
			if err != nil {
				return err
			}
			if nudged {
				return nil
			}
			is, found, err := s.getAgent(ctx, a.ID)
			if err != nil || !found {
				return err
			}
			curTr, err := s.q.GetAgentTransition(ctx, a.ID)
			if err != nil || !sameTime(curTr.IdleAt, tr.IdleAt) || is.PendingText != nil {
				return err
			}
			return s.failTransition(ctx, a.ID, "it ended its handover turn, and still has work that is not pushed: "+left)
		case r.Code == CodeBusy:
			if why := s.transitionAwayTooLong(a.ID, now, stillRuns); why != "" {
				return s.failTransition(ctx, a.ID, why)
			}
			return nil
		}
		if why := s.transitionAwayTooLong(a.ID, now, "its workspace's daemon does not answer"); why != "" {
			return s.failTransition(ctx, a.ID, why)
		}
		return nil
	}
	claimed, err := s.claimTransition(ctx, a, tr)
	if err != nil || !claimed {
		return err
	}
	tr, err = s.q.GetAgentTransition(ctx, a.ID)
	if err != nil {
		return err
	}
	s.transitionAnswers(a.ID)
	return s.finishTransition(ctx, a, tr)
}

func (s *Service) claimTransition(ctx context.Context, a store.AgentWorktree, tr store.AgentTransition) (bool, error) {
	at := s.now().Truncate(time.Microsecond)
	claimed := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || row.State != apigen.AgentStateActive.String() || row.RunState != a.RunState || row.PendingText != nil ||
			!sameTime(row.WaitingSince, a.WaitingSince) || claimedForRemoval(row) || s.dialogOpen(row) {
			return err
		}
		if state, known := s.activity.stateOf(row); known && state == apigen.AgentActivityStateBusy.String() {
			return nil
		}
		cur, err := q.LockAgentTransition(ctx, a.ID)
		if err != nil || cur.Status != apigen.AgentTransitionStatusHandover.String() || cur.ClaimedAt != nil || !sameTime(cur.IdleAt, tr.IdleAt) {
			return err
		}
		n, err := q.ClaimAgentTransition(ctx, store.ClaimAgentTransitionParams{ClaimedAt: &at, SourceAgentID: a.ID})
		claimed = n > 0
		return err
	})
	return claimed, err
}

// finishTransition captures the handover from transcripthost, spawns the replacement ad-hoc agent
// in the same running workspace (when target_harness is set), removes the old agent, and marks COMPLETED.
func (s *Service) finishTransition(ctx context.Context, a store.AgentWorktree, tr store.AgentTransition) error {
	now := s.now().Truncate(time.Microsecond)
	// 1. Capture and persist handover text from transcripthost so it survives container teardown.
	// Wait non-blockingly for TranscriptShipper to flush the final assistant chunk before persisting (qits-6034).
	if tr.HandoverAt == nil {
		text, ready := s.captureHandover(ctx, a, tr, now)
		if !ready {
			return nil
		}
		if err := s.q.SetAgentTransitionHandover(ctx, store.SetAgentTransitionHandoverParams{
			HandoverText:  &text,
			HandoverAt:    &now,
			SourceAgentID: a.ID,
		}); err != nil {
			return err
		}
		tr.HandoverText, tr.HandoverAt = &text, &now
	}

	if a.WorkspaceID == nil {
		return s.failTransition(ctx, a.ID, "its workspace is gone")
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil {
		return err
	}
	if w == nil {
		return s.failTransition(ctx, a.ID, "its workspace is gone")
	}

	// 2. Spawn replacement ad-hoc agent in the SAME running workspace BEFORE removing the old agent.
	if tr.TargetHarness != nil && tr.ReplacementAgentID == nil {
		if !liveRuntime(*w) {
			return s.failTransition(ctx, a.ID, "its workspace is no longer running")
		}
		targetAdmin := a.AdminAgent
		if tr.TargetAdmin != nil {
			targetAdmin = *tr.TargetAdmin
		}
		repl, err := s.spawnAdhocReplacement(ctx, a, *w, *tr.TargetHarness, targetAdmin, deref(tr.HandoverText), tr.RequestedBy)
		if err != nil {
			return s.failTransition(ctx, a.ID, "could not create replacement ad-hoc agent: "+err.Error())
		}
		if err := s.q.SetAgentTransitionReplacement(ctx, store.SetAgentTransitionReplacementParams{
			ReplacementAgentID: &repl.ID,
			SourceAgentID:      a.ID,
		}); err != nil {
			return err
		}
		tr.ReplacementAgentID = &repl.ID
	}

	// 2.5. Reassign open work items held by the departing agent to the replacement in qits-projects
	// BEFORE removing the old agent, otherwise EndedAgentsConsumer unassigns them on AgentRemoved (qits-6036).
	if tr.ReplacementAgentID != nil {
		if err := s.transferAdhocWork(ctx, a, *tr.ReplacementAgentID); err != nil {
			if why := s.transitionAwayTooLong(a.ID, now, "could not transfer assigned work items to replacement agent: "+err.Error()); why != "" {
				return s.failTransition(ctx, a.ID, why)
			}
			s.log().Warn("retrying ad-hoc work transfer before removing old agent", "agent", a.ID, "replacement", *tr.ReplacementAgentID, "error", err)
			return nil
		}
		s.transitionAnswers(a.ID)
	}

	// 3. Remove the old ad-hoc agent (workspace stays alive when replacement exists).
	stopped := false
	if s.daemonLive(w.ID) {
		whole := s.endsWith(ctx, a)
		if tr.TargetHarness != nil {
			// The replacement agent has not been started on the daemon yet, so on disk this
			// agent is still the only directory; tell the daemon the workspace stays alive (qits-6030).
			whole = ptr(false)
		}
		switch o := s.removeOn(ctx, w.ID, a.ID, false, whole); o {
		case outcomeOK:
			stopped = true
		case outcomeUnknownAgent:
		default:
			if why := s.transitionAwayTooLong(a.ID, now, "its workspace's daemon did not remove the old agent ("+string(o)+")"); why != "" {
				return s.failTransition(ctx, a.ID, why)
			}
			return nil
		}
	}
	detail := "handed over and decommissioned"
	if tr.TargetID != nil && *tr.TargetID != "" {
		detail = "transitioned to " + *tr.TargetID
	} else if tr.TargetHarness != nil {
		detail = "transitioned to " + *tr.TargetHarness
	}
	s.markRemovedWhen(ctx, a.ID, RemovedDiscarded, stopped, detail, tr.RequestedBy, nil)
	if _, err := s.afterAdhoc(ctx, a, *w, tr.RequestedBy); err != nil {
		return err
	}

	// 4. Mark transition COMPLETED.
	if err := s.q.CompleteAgentTransition(ctx, store.CompleteAgentTransitionParams{
		CompletedAt:   ptr(s.now().Truncate(time.Microsecond)),
		SourceAgentID: a.ID,
	}); err != nil {
		return err
	}
	s.clearTransitionState(a.ID)
	s.log().Info("an ad-hoc agent transition completed", "agent", a.ID, "targetHarness", deref(tr.TargetHarness),
		"targetId", deref(tr.TargetID), "replacement", tr.ReplacementAgentID, "handoverBytes", len(deref(tr.HandoverText)))
	s.Kick()
	return nil
}

// spawnAdhocReplacement creates the replacement ad-hoc agent in the same running workspace,
// preserving projectSlug, work item / open standing claims, applying targetAdmin, and seeding PendingText with handover.
func (s *Service) spawnAdhocReplacement(ctx context.Context, old store.AgentWorktree, w store.Workspace, targetHarness string, targetAdmin bool, handover, by string) (store.AgentWorktree, error) {
	if isNodeHome(w) && targetAdmin {
		return store.AgentWorktree{}, &lifecycle.Refusal{
			Status:  http.StatusForbidden,
			Code:    CodeAdhocAdminOnly,
			Message: "Node-hosted ad-hoc agents cannot be admin agents.",
		}
	}
	projSlug := deref(old.ProjectSlug)
	var declared []StandingAgentDecl
	if s.Projects != nil && projSlug != "" {
		if _, d, err := s.adhocProject(ctx, projSlug); err == nil {
			declared = d
		}
	}
	name, err := s.adhocName(ctx, projectRef{slug: projSlug}, declared, "")
	if err != nil {
		return store.AgentWorktree{}, err
	}
	openClaims, err := s.q.ListOpenStandingClaimsByAgent(ctx, old.ID)
	if err != nil {
		return store.AgentWorktree{}, err
	}
	seed := notify.WrapNotification(adhocReplacementHandover(deref(old.AgentName), old.ID, old.Harness, old.AdminAgent, targetAdmin, deref(old.SessionID), handover))
	now := s.now().Truncate(time.Microsecond)
	in := store.InsertAdhocAgentParams{
		ID:                uuid.Must(uuid.NewV7()),
		WorkspaceID:       &w.ID,
		RepositoryID:      deref(old.RepositoryID),
		RepositoryProject: old.RepositoryProject,
		RepositoryName:    old.RepositoryName,
		ProjectSlug:       old.ProjectSlug,
		AgentName:         &name,
		EntityID:          old.EntityID,
		TicketID:          old.TicketID,
		EpicID:            old.EpicID,
		WrapperBranch:     ptr(adhocBranchSpace + name),
		Harness:           targetHarness,
		CreatedAt:         now,
		PlacedAt:          &now,
		CausationID:       causation(ctx),
		AdminAgent:        targetAdmin,
		Numbered:          old.AdhocNumber != nil,
		StartedBy:         old.StartedBy,
	}
	var repl store.AgentWorktree
	err = s.tx(ctx, func(q *store.Queries) error {
		var ierr error
		repl, ierr = q.InsertAdhocAgent(ctx, in)
		for range 3 {
			if !violates(ierr, "uq_agent_worktree_active_adhoc_number") {
				break
			}
			repl, ierr = q.InsertAdhocAgent(ctx, in)
		}
		if ierr != nil {
			return ierr
		}
		repl.PendingText = &seed
		if err := update(ctx, q, repl); err != nil {
			return err
		}
		for _, c := range openClaims {
			if _, err := q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{
				ID:          uuid.Must(uuid.NewV7()),
				AgentID:     repl.ID,
				EntityID:    c.EntityID,
				QualifiedID: c.QualifiedID,
				Archetype:   c.Archetype,
				Title:       c.Title,
				ClaimedAt:   now,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return store.AgentWorktree{}, err
	}
	s.audit(repl, "created as replacement for "+old.ID.String()+" ("+old.Harness+" -> "+targetHarness+")", by, "", repl.RunState)
	if s.mintToken(ctx, repl.ID) {
		s.markRemoved(ctx, repl.ID, RemovedDiscarded, false, detailLeaderGone, provisionFailedBy)
		return store.AgentWorktree{}, leaderGone()
	}
	s.settled(ctx, repl)
	return repl, nil
}

// transferAdhocWork reassigns every open work item currently held by old in qits-projects
// to replID so that removing old (which emits AgentRemoved/DISCARDED) does not cause
// qits-projects' EndedAgentsConsumer to unassign them (qits-6036).
func (s *Service) transferAdhocWork(ctx context.Context, old store.AgentWorktree, replID uuid.UUID) error {
	if s.Projects == nil {
		return nil
	}
	proj := strings.TrimSpace(deref(old.ProjectSlug))
	name := strings.TrimSpace(deref(old.AgentName))
	var (
		items []WorkItem
		err   error
	)
	if proj != "" && name != "" {
		items, err = s.Projects.ListAssignedWork(ctx, proj, old.ID, name)
	} else {
		items, err = s.Projects.ListHeldWork(ctx, old.ID)
	}
	if err != nil {
		return err
	}
	transferred := 0
	for _, item := range items {
		if atAnEnd(item.Status) {
			continue
		}
		ref := cmp.Or(strings.TrimSpace(item.QualifiedID), strings.TrimSpace(item.ID))
		if ref == "" {
			continue
		}
		hasID := item.AssigneeID != nil && strings.TrimSpace(*item.AssigneeID) != ""
		if err := s.Projects.ReassignWork(ctx, ref, old.ID, name, hasID, replID); err != nil {
			return err
		}
		transferred++
	}
	if transferred > 0 {
		s.log().Info("transferred open work items to replacement ad-hoc agent",
			"agent", old.ID, "replacement", replID, "count", transferred)
		s.syncStandingAgentByID(ctx, replID)
	}
	return nil
}

func (s *Service) failTransition(ctx context.Context, id uuid.UUID, reason string) error {
	reason = bounded(reason, keptLength+200)
	if err := s.q.FailAgentTransition(ctx, store.FailAgentTransitionParams{
		FailureReason: &reason,
		CompletedAt:   ptr(s.now().Truncate(time.Microsecond)),
		SourceAgentID: id,
	}); err != nil {
		return err
	}
	s.clearTransitionState(id)
	s.log().Info("an ad-hoc agent transition failed: "+reason, "agent", id)
	if a, found, err := s.getAgent(ctx, id); err == nil && found {
		s.settled(ctx, a)
	}
	return nil
}

func (s *Service) transitionAwayTooLong(id uuid.UUID, now time.Time, why string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	since, ok := s.transitionAway[id]
	if !ok {
		s.transitionAway[id] = now
		return ""
	}
	if since.Add(removalPatience).After(now) {
		return ""
	}
	return why
}

func (s *Service) transitionAnswers(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.transitionAway, id)
}

type handoverSettle struct {
	startedAt     time.Time
	lastChangedAt time.Time
	lastText      string
	timer         *time.Timer
}

// captureHandover reads the departing agent's final assistant message from transcripthost,
// waiting non-blockingly for the daemon's TranscriptShipper to flush the final chunk after
// tr.IdleAt before returning ready=true (qits-6034).
func (s *Service) captureHandover(ctx context.Context, a store.AgentWorktree, tr store.AgentTransition, now time.Time) (string, bool) {
	if s.Handovers == nil {
		return "", true
	}
	var text string
	got, err := s.Handovers.LastAnswer(ctx, a.ID, deref(a.SessionID))
	if err != nil {
		s.log().Warn("could not read ad-hoc handover from transcript store", "agent", a.ID, "error", err)
	} else {
		text = strings.TrimSpace(got)
	}
	if s.HandoverSettle <= 0 {
		return text, true
	}
	minWait := s.HandoverSettle
	quietWait := min(1500*time.Millisecond, max(minWait/3, 50*time.Millisecond))
	maxWait := 3 * minWait
	since := now
	if tr.IdleAt != nil && !tr.IdleAt.After(now) {
		since = *tr.IdleAt
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.transitionSettle[a.ID]
	if !ok {
		st = &handoverSettle{startedAt: now, lastChangedAt: now, lastText: text}
		s.transitionSettle[a.ID] = st
	} else if text != st.lastText {
		st.lastText = text
		st.lastChangedAt = now
	}
	readyAt := since.Add(minWait)
	if q := st.lastChangedAt.Add(quietWait); q.After(readyAt) {
		readyAt = q
	}
	if capAt := st.startedAt.Add(maxWait); readyAt.After(capAt) {
		readyAt = capAt
	}
	if !now.Before(readyAt) {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(s.transitionSettle, a.ID)
		return text, true
	}
	delay := min(readyAt.Sub(now), time.Second)
	if delay < 20*time.Millisecond {
		delay = 20 * time.Millisecond
	}
	if st.timer == nil {
		id := a.ID
		st.timer = time.AfterFunc(delay, func() {
			s.mu.Lock()
			if cur := s.transitionSettle[id]; cur != nil {
				cur.timer = nil
			}
			s.mu.Unlock()
			s.Kick()
		})
	}
	return "", false
}

func (s *Service) clearTransitionState(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.transitionAway, id)
	delete(s.transitionNudged, id)
	if st := s.transitionSettle[id]; st != nil {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(s.transitionSettle, id)
	}
}

// nudgeTransitionLeftover gives an ad-hoc agent one follow-up turn when its handover turn
// ends with unpushed or uncommitted work (for example after a transient API drop mid-handover,
// qits-6030). Returns true when a nudge was queued.
func (s *Service) nudgeTransitionLeftover(ctx context.Context, id uuid.UUID, tr store.AgentTransition, left string) (bool, error) {
	s.mu.Lock()
	already := s.transitionNudged[id]
	s.mu.Unlock()
	if already {
		return false, nil
	}
	nudge := notify.WrapNotification("Your handover turn ended, but work is still not pushed: " + left +
		". Commit and push anything you want to keep or discard the rest, then output your structured handover as your final response.")
	var a store.AgentWorktree
	nudged := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || row.State != apigen.AgentStateActive.String() || row.PendingText != nil {
			return err
		}
		cur, err := q.LockAgentTransition(ctx, id)
		if err != nil || cur.Status != apigen.AgentTransitionStatusHandover.String() || cur.ClaimedAt != nil || !sameTime(cur.IdleAt, tr.IdleAt) {
			return err
		}
		s.appendTurn(&row, nudge, false)
		if err := update(ctx, q, row); err != nil {
			return err
		}
		if err := q.SetAgentTransitionTurn(ctx, store.SetAgentTransitionTurnParams{
			HeardAt:       cur.HeardAt,
			IdleAt:        nil,
			SeenAt:        cur.SeenAt,
			SourceAgentID: id,
		}); err != nil {
			return err
		}
		a, nudged = row, true
		return nil
	})
	if err != nil || !nudged {
		return false, err
	}
	s.mu.Lock()
	s.transitionNudged[id] = true
	delete(s.transitionAway, id)
	s.mu.Unlock()
	s.log().Info("nudged ad-hoc agent to finish handover cleanup", "agent", id, "leftover", left)
	s.settled(ctx, a)
	s.Kick()
	return true, nil
}

func (s *Service) transitionNotHearing(a store.AgentWorktree, tr store.AgentTransition, now time.Time) string {
	after := s.Settings.UnheardAfter
	if after <= 0 {
		after = removalPatience
	}
	held := deref(a.SaidHeldReason)
	since := tr.RequestedAt
	times := []time.Time{s.daemonSeen(*a.WorkspaceID).connectedAt, s.activity.freeAt(a)}
	if tr.IdleAt != nil {
		times = append(times, *tr.IdleAt)
	}
	for _, at := range times {
		if at.After(since) {
			since = at
		}
	}
	background := held == "BACKGROUND_WORK"
	if background {
		after = max(after, removalPatience)
	}
	if since.Add(after).After(now) {
		return ""
	}
	const unheard = "it could not be given its handover prompt: "
	switch {
	case s.dialogOpen(a) || held == "DIALOG":
		return unheard + "a dialog in its terminal waits for an answer"
	case held == "NOTIFICATIONS_BLOCKED":
		return unheard + "notifications are blocked in its terminal"
	case held == "DRAFT" || held == "LINE_BUSY":
		return unheard + "its input line has text that is not sent"
	case held == "MENU":
		return unheard + "a menu is open in its terminal"
	case background:
		return unheard + "something of it still runs in the background"
	}
	return unheard + "it did not take the message"
}
