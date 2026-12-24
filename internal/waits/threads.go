package waits

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// A review thread's wait (qits-3639): whoever starts a review thread on a
// release request holds a wait on its end without declaring one. From the
// thread's first comment (ReleaseRequestThreadCommented first=true) the
// listener declares, for its starter, a wait on ReleaseRequestThreadResolved
// with two groups: threadId=<id> resolved=true, and threadId=<id>
// requestEnded=true (qits-release-service publishes that for every unresolved
// thread of a request that ends). So it closes with the normal wait-close
// turn when the thread is resolved or its request ends.
//
//   - It is a lifetime wait (Declaration.Lifetime): it has no expiry, since
//     the thread is certain to end. It still closes when its holder goes: a
//     workspace agent's when the agent leaves ACTIVE (the sweep), a project
//     agent's when its item drops.
//   - The holder is the starter: the ACTIVE workspace agent whose credential
//     it is, or a project agent (tok-project-agent-…). A project agent's
//     wait is held for a work item; it is the item of an anchor branch the
//     starter added (anchorBranches[].addedBy = startedBy, workQualifiedId
//     set). With no such branch the event says nothing of the starter's item,
//     so no wait is declared, and that is logged. Anybody else (a person, a
//     desk) holds none.
//   - It is declared once: not while the holder has an OPEN wait on the
//     thread's ReleaseRequestThreadResolved.
//   - A holder at the cap (MaxOpen) gets none; that is logged, not retried.

// The review-thread events (qits-release-service).
const (
	ReleaseRequestThreadCommented = "ReleaseRequestThreadCommented"
	ReleaseRequestThreadResolved  = "ReleaseRequestThreadResolved"
)

const pathThreadID = "threadId"

// ThreadDeclaration is the wait a thread's first comment declares for its
// starter.
func ThreadDeclaration(threadID, requestQualifiedID string) Declaration {
	groups := [][]selection.Condition{
		{{Path: pathThreadID, Op: selection.Exact, Value: threadID}, {Path: "resolved", Op: selection.Exact, Value: "true"}},
		{{Path: pathThreadID, Op: selection.Exact, Value: threadID}, {Path: "requestEnded", Op: selection.Exact, Value: "true"}},
	}
	return Declaration{Label: ptr("review thread " + threadID + " on " + requestQualifiedID),
		Selection: &selection.Selection{Event: ReleaseRequestThreadResolved, When: groups}, Lifetime: true}
}

// coversThread tells whether one of the waits already waits on the thread:
// an OPEN wait on ReleaseRequestThreadResolved whose every group names it.
func coversThread(open []store.AgentWait, threadID string) bool {
	return slices.ContainsFunc(open, func(w store.AgentWait) bool {
		if w.State != apigen.AgentWaitStateOpen.String() || deref(w.EventName) != ReleaseRequestThreadResolved {
			return false
		}
		sel, _ := storedSelection(w.Selection)
		if sel == nil || len(sel.When) == 0 {
			return false
		}
		for _, g := range sel.When {
			if !slices.ContainsFunc(g, func(c selection.Condition) bool {
				return c.Path == pathThreadID && c.Op == selection.Exact && c.Value == threadID
			}) {
				return false
			}
		}
		return true
	})
}

// declareThreadWait declares the thread's wait for its starter, from a
// ReleaseRequestThreadCommented. Only a lookup or a write that may work next
// time is returned.
func (s *Service) declareThreadWait(ctx context.Context, obj map[string]any) error {
	if first, _ := obj["first"].(bool); !first {
		return nil
	}
	threadID, _ := text(obj, pathThreadID)
	starter, _ := text(obj, "startedBy")
	request, _ := text(obj, "releaseRequestQualifiedId")
	if javaBlank(threadID) || javaBlank(starter) || javaBlank(request) {
		return nil
	}
	threadID, starter = javaTrim(threadID), javaTrim(starter)
	d := ThreadDeclaration(threadID, request)
	agent, err := s.q.FindActiveAgentByTokenSubject(ctx, starter)
	switch {
	case err == nil:
		open, err := s.q.ListWaitsOfAgent(ctx, store.ListWaitsOfAgentParams{AgentID: agent.ID, State: ptr(apigen.AgentWaitStateOpen.String())})
		if err != nil {
			return err
		}
		if coversThread(open, threadID) {
			return nil
		}
		_, err = s.Create(ctx, agent.ID, d)
		return s.threadDeclared(err, starter, threadID, request)
	case !isNoRows(err):
		return err
	}
	if !strings.HasPrefix(starter, projectAgentPrefix) {
		return nil
	}
	ref := starterItem(obj, starter)
	if ref == "" || s.WorkItems == nil {
		s.log().Info("a project agent's review-thread wait was not declared: no anchor branch it added names its item",
			"holder", starter, "thread", threadID, "request", request)
		return nil
	}
	item, found, err := s.WorkItems.FindWorkItem(ctx, ref)
	if err != nil {
		return err
	}
	if !found || (item.Archetype != "EPIC" && item.Archetype != "TICKET") {
		return nil
	}
	workID, err1 := uuid.Parse(item.ID)
	projectID, err2 := uuid.Parse(item.ProjectID)
	if err1 != nil || err2 != nil || item.QualifiedID == "" {
		return nil
	}
	open, err := s.ListForProjectAgent(ctx, starter, projectID, &workids.Ref{QualifiedID: item.QualifiedID, WorkID: item.ID}, ptr(apigen.AgentWaitStateOpen.String()))
	if err != nil {
		return err
	}
	if coversThread(open, threadID) {
		return nil
	}
	_, err = s.CreateForProjectAgent(ctx, starter, projectID, workID, item.QualifiedID, item.ProjectSlug, d)
	return s.threadDeclared(err, starter, threadID, request)
}

// starterItem is the work item of the first anchor branch the starter added
// that names one; "" when none does.
func starterItem(obj map[string]any, starter string) string {
	branches, _ := obj["anchorBranches"].([]any)
	for _, b := range branches {
		bo, ok := b.(map[string]any)
		if !ok {
			continue
		}
		by, _ := text(bo, pathAddedBy)
		item, _ := text(bo, "workQualifiedId")
		if javaTrim(by) == starter && !javaBlank(item) {
			return javaTrim(item)
		}
	}
	return ""
}

// threadDeclared logs a declaration a refusal stopped (a full cap, an agent
// that stopped meanwhile), which another delivery would not change; any
// other failure is returned.
func (s *Service) threadDeclared(err error, holder, threadID, request string) error {
	var refused *Error
	if errors.As(err, &refused) {
		s.log().Warn("a review thread's wait was refused", "holder", holder, "thread", threadID, "request", request,
			"reason", refused.Message)
		return nil
	}
	if err == nil {
		s.log().Info("a review thread's wait was declared", "holder", holder, "thread", threadID, "request", request)
	}
	return err
}
