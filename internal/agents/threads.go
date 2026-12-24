package agents

import (
	"cmp"
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Review-thread notices (qits-3639). qits-release-service publishes a
// ReleaseRequestThreadCommented for every comment written on a release
// request's review thread (create, reply, edit), naming whom to tell. This
// listener tells the workspace agents among them:
//
//   - every recipient principal that is the commissioned token subject of an
//     ACTIVE agent (work or standing);
//   - every anchorBranches[].addedBy that is one;
//   - every @<name> mention matching an ACTIVE standing agent of the event's project;
//   - for an anchor branch whose addedBy is not an active agent, the live
//     agent of the work item the branch names (workQualifiedId).
//
// An agent hears one revision of one comment once, however many of these
// rules name it, and never its own comment: thread_notice is claimed in the
// transaction that appends the turn, so a redelivered event tells nobody
// twice. When the comment has anchor branches and none of them reached an
// agent, ReleaseRequestThreadUnattended says so, once per revision.

// ThreadNoticesID is the thread-notice listener's consumer id: storage, never
// change it.
const ThreadNoticesID = "qits-workspaces-goservice.ThreadNotices"

// The events of the review threads.
const (
	NameThreadCommented  = "ReleaseRequestThreadCommented"
	NameThreadUnattended = "ReleaseRequestThreadUnattended"
)

// unattendedNamespace makes a revision's ReleaseRequestThreadUnattended id:
// the same revision is announced under the same id, which qits-events takes
// as a replay.
var unattendedNamespace = uuid.MustParse("6f0b7d0e-3639-4c1a-9e57-7468726561ff")

// ThreadCommented is the part of ReleaseRequestThreadCommented the notices
// read.
type ThreadCommented struct {
	ProjectID   string `json:"projectId"`
	ProjectSlug string `json:"projectSlug"`
	// RequestID is only handed on, in ThreadUnattended.
	RequestID                 string `json:"requestId"`
	ReleaseRequestQualifiedID string `json:"releaseRequestQualifiedId"`
	ThreadID                  string `json:"threadId"`
	CommentID                 string `json:"commentId"`
	Revision                  int    `json:"revision"`
	First                     bool   `json:"first"`
	Edited                    bool   `json:"edited"`
	Author                    string `json:"author"`
	StartedBy                 string `json:"startedBy"`
	Anchor                    *struct {
		Path      string `json:"path"`
		LineStart int    `json:"lineStart"`
		LineEnd   int    `json:"lineEnd"`
	} `json:"anchor"`
	Recipients []struct {
		Principal string   `json:"principal"`
		Rules     []string `json:"rules"`
	} `json:"recipients"`
	AnchorBranches []struct {
		Branch          string `json:"branch"`
		AddedBy         string `json:"addedBy"`
		WorkQualifiedID string `json:"workQualifiedId"`
	} `json:"anchorBranches"`
	Mentions []string `json:"mentions"`
}

// ThreadUnattended is ReleaseRequestThreadUnattended: a comment's anchor
// branches reached nobody.
type ThreadUnattended struct {
	ProjectID                 string   `json:"projectId"`
	ProjectSlug               string   `json:"projectSlug,omitempty"`
	RequestID                 string   `json:"requestId"`
	ReleaseRequestQualifiedID string   `json:"releaseRequestQualifiedId"`
	ThreadID                  string   `json:"threadId"`
	CommentID                 string   `json:"commentId"`
	Revision                  int      `json:"revision"`
	Branches                  []string `json:"branches"`
}

// ThreadTurnText is what an agent is told of a comment:
// (<author> commented on review thread <thread> of <request>[ at
// <path>:<start>[-<end>]]; read it with `qits release-request comments
// --request <request>`).
func ThreadTurnText(e ThreadCommented) string {
	verb := "commented on"
	if e.Edited {
		verb = "edited a comment on"
	}
	var b strings.Builder
	b.WriteString("(" + e.Author + " " + verb + " review thread " + e.ThreadID + " of " + e.ReleaseRequestQualifiedID)
	if e.Anchor != nil && e.Anchor.Path != "" {
		b.WriteString(" at " + e.Anchor.Path + ":" + strconv.Itoa(e.Anchor.LineStart))
		if e.Anchor.LineEnd > e.Anchor.LineStart {
			b.WriteString("-" + strconv.Itoa(e.Anchor.LineEnd))
		}
	}
	b.WriteString("; read it with `qits release-request comments --request " + e.ReleaseRequestQualifiedID + "`)")
	return b.String()
}

func (s *Service) threadListener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: ThreadNoticesID,
		Names:      []string{NameThreadCommented},
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var e ThreadCommented
			if err := f.Decode(&e); err != nil {
				// A payload that does not bind is settled, not retried.
				s.log().Debug("a ReleaseRequestThreadCommented did not bind; ignored", "event", f.ID, "error", err)
				return nil
			}
			return s.OnThreadCommented(ctx, e, f.OccurredAt)
		},
	}
}

// OnThreadCommented tells the agents a comment concerns. A lookup or a write
// that failed is returned, so the event is delivered again; what was told
// already is not told again.
func (s *Service) OnThreadCommented(ctx context.Context, e ThreadCommented, occurredAt time.Time) error {
	e.CommentID, e.ThreadID, e.Author = trimSpace(e.CommentID), trimSpace(e.ThreadID), trimSpace(e.Author)
	if e.CommentID == "" || e.ThreadID == "" || e.ReleaseRequestQualifiedID == "" {
		return nil
	}
	e.ProjectID = cmp.Or(trimSpace(e.ProjectID), trimSpace(e.ProjectSlug)) // either names the project (qits-4935)
	var order []uuid.UUID
	told := map[uuid.UUID]bool{}
	tell := func(a store.AgentWorktree) {
		if told[a.ID] || (e.Author != "" && deref(a.CommissionedTokenSubject) == e.Author) {
			return
		}
		told[a.ID] = true
		order = append(order, a.ID)
	}
	for _, r := range e.Recipients {
		a, found, err := s.activeBySubject(ctx, r.Principal)
		if err != nil {
			return err
		}
		if found {
			tell(a)
		}
	}
	reached := false
	var branches []string
	for _, b := range e.AnchorBranches {
		branches = append(branches, b.Branch)
		addedBy := trimSpace(b.AddedBy)
		a, found, err := s.activeBySubject(ctx, addedBy)
		if err != nil {
			return err
		}
		switch {
		case found:
			reached = true
			tell(a)
		case trimSpace(b.WorkQualifiedID) != "":
			a, found, err := s.liveOfItem(ctx, trimSpace(b.WorkQualifiedID))
			if err != nil {
				return err
			}
			if found {
				reached = true
				tell(a)
			}
		}
	}
	if project := projectRefOf(e.ProjectID, e.ProjectSlug); len(e.Mentions) > 0 && !project.isZero() {
		roster, err := s.namedAgents(ctx, project)
		if err != nil {
			return err
		}
		for i, m := range e.Mentions {
			if i == maxMentions {
				break
			}
			mention := strings.ToLower(trimSpace(m))
			for _, a := range roster {
				if a.AgentName != nil && strings.ToLower(trimSpace(*a.AgentName)) == mention {
					tell(a)
				}
			}
		}
	}
	text := ThreadTurnText(e)
	for _, id := range order {
		if err := s.deliverNotice(ctx, id, e.CommentID, e.Revision, text); err != nil {
			return err
		}
	}
	if len(e.AnchorBranches) > 0 && !reached {
		return s.announceUnattended(ctx, e, branches, occurredAt)
	}
	return nil
}

// activeBySubject is the ACTIVE workspace agent whose own credential has the
// subject.
func (s *Service) activeBySubject(ctx context.Context, subject string) (store.AgentWorktree, bool, error) {
	subject = trimSpace(subject)
	if subject == "" {
		return store.AgentWorktree{}, false, nil
	}
	a, err := s.q.FindActiveAgentByTokenSubject(ctx, subject)
	if isNoRows(err) {
		return a, false, nil
	}
	return a, err == nil, err
}

// liveOfItem is the live agent of the work item named by its qualified id, as
// DeliverToWork picks it.
func (s *Service) liveOfItem(ctx context.Context, qualifiedID string) (store.AgentWorktree, bool, error) {
	item, err := s.eventRef(ctx, "", qualifiedID)
	if err != nil || item.IsZero() {
		return store.AgentWorktree{}, false, err
	}
	live, err := s.q.ListLiveAgentsByWork(ctx, store.ListLiveAgentsByWorkParams(item))
	if err != nil || len(live) == 0 {
		return store.AgentWorktree{}, false, err
	}
	return live[0], true, nil
}

// deliverNotice appends the turn to the agent's pending_text, once per
// comment revision: the claim and the append commit together. As every
// platform turn, it never wakes a STOPPED agent.
func (s *Service) deliverNotice(ctx context.Context, id uuid.UUID, commentID string, revision int, text string) error {
	var a store.AgentWorktree
	said := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || row.State == apigen.AgentStateRemoved.String() {
			return err
		}
		n, err := q.ClaimThreadNotice(ctx, store.ClaimThreadNoticeParams{CommentID: commentID, Revision: int32(revision),
			AgentID: id, NoticedAt: s.now()})
		if err != nil || n == 0 {
			return err
		}
		s.appendTurn(&row, text, false)
		a, said = row, true
		return update(ctx, q, row)
	})
	if err != nil || !said {
		return err
	}
	s.log().Info("an agent was told of a review-thread comment", "agent", id, "comment", commentID, "revision", revision)
	if a.RunState != apigen.AgentRunStateStopped.String() {
		s.bringUp(ctx, a)
		s.Kick()
	}
	return nil
}

// announceUnattended publishes the revision's ReleaseRequestThreadUnattended
// once: its claim commits only once the bus took the event, under an id the
// revision fixes.
func (s *Service) announceUnattended(ctx context.Context, e ThreadCommented, branches []string, occurredAt time.Time) error {
	if s.Bus == nil {
		return nil
	}
	return s.tx(ctx, func(q *store.Queries) error {
		n, err := q.ClaimThreadNotice(ctx, store.ClaimThreadNoticeParams{CommentID: e.CommentID, Revision: int32(e.Revision),
			AgentID: uuid.Nil, NoticedAt: s.now()})
		if err != nil || n == 0 {
			return err
		}
		id := uuid.NewSHA1(unattendedNamespace, []byte(e.CommentID+"/"+strconv.Itoa(e.Revision)))
		if _, err := s.Bus.Publish(context.WithoutCancel(ctx), eventstream.Event{ID: id.String(), Name: NameThreadUnattended,
			OccurredAt: occurredAt, Payload: ThreadUnattended{ProjectID: e.ProjectID, RequestID: e.RequestID,
				ProjectSlug:               cmp.Or(trimSpace(e.ProjectSlug), slugOnly(s.twins.slug(ctx, e.ProjectID))),
				ReleaseRequestQualifiedID: e.ReleaseRequestQualifiedID, ThreadID: e.ThreadID, CommentID: e.CommentID,
				Revision: e.Revision, Branches: branches}}); err != nil {
			return err
		}
		s.log().Info("nobody could be told of a review-thread comment on its anchor branches", "request",
			e.ReleaseRequestQualifiedID, "thread", e.ThreadID, "comment", e.CommentID, "branches", branches)
		return nil
	})
}
